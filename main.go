// curator looks after a self-hosted media library (named plex-clean until v2.14): it cleans up and archives what
// has been watched, keeps downloads healthy, searches for better releases and follows the owner's Simkl/Seerr lists.
//
// It receives "watched" events from Plex (media.scrobble webhooks) and Jellyfin (Webhook plugin,
// PlaybackStop with PlayedToCompletion), writes a marker file per watched item, and queues episodes. A poll of both
// servers' watched marks catches what the webhooks miss, including episodes marked watched by hand (watched_poll.go).
// After a grace period, episodes of shows that Sonarr manages are handled according to the show's tags:
//   - DELETE_TAG (default "delete-after-watch"): the episode file is deleted through Sonarr.
//   - ARCHIVE_TAG (default "archive"): the file is copied to ARCHIVE_DIR/<show>/, then deleted through Sonarr.
//
// Both unmonitor the episode so Sonarr doesn't fetch it again. Movies in the MOVIE_DELETE_USERS folders are deleted
// through Radarr after their owner watched them, unless they are being archived (movie_cleanup.go). Shows and movies requested through Seerr are moved into
// their requester's folder (USER_FOLDERS, see routing.go). With Simkl configured, Seerr's blocklist and Radarr follow
// the owner's Simkl lists (simkl.go). Shows Sonarr doesn't manage can be listed in
// ARCHIVE_SHOWS / DELETE_SHOWS instead; their files are found in SEARCH_DIRS by release name. Separately, a
// periodic sweep removes completed qBittorrent torrents whose videos are all gone (formerly qbittorrent-cleaner), and an
// upgrade search looks for better releases of new episodes and movies (upgrade.go), measuring what arrives (imports.go).
// /metrics serves Prometheus metrics (metrics.go).
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port          int
	OutputDir     string // marker files; empty disables
	StateFile     string // pending queue
	GracePeriod   time.Duration
	CheckInterval time.Duration
	DryRun        bool
	Debug         bool

	SonarrURL            string
	SonarrAPIKey         string
	DeleteTag            string
	ArchiveTag           string
	ArchiveDir           string
	AnimeArchiveDir      string // archive for Sonarr series of type anime; empty uses ArchiveDir
	MovieArchiveDir      string // Radarr movies tagged MovieArchiveTag are moved here (movies.go); empty disables
	MovieArchiveHostPath string // the same folder as Jellyfin sees it (version merging)
	MovieArchiveTag      string
	MergeStateFile       string // archived movies waiting for their merge in Jellyfin
	ArchiveWaitStateFile string // movies for the archive waiting for a running download (movie_downloads.go)
	JellyfinURL          string
	JellyfinAPIKey       string
	JellyfinArchiveUsers []string // their Jellyfin favourites (movies) are archived like the Radarr tag
	MovieDeleteUsers     []string // USER_FOLDERS keys whose watched movies are deleted after the grace period (movie_cleanup.go)
	ArchiveShows         []string // shows not in Sonarr, handled by file name (see files.go)
	DeleteShows          []string
	SearchDirs           []string

	RadarrURL    string
	RadarrAPIKey string
	UserFolders  map[string]string // Seerr user name -> base folder (USER_FOLDERS)
	Watchers     map[string]string // viewing account -> USER_FOLDERS key (WATCHERS, owners.go)
	TVSubdir     string
	MovieSubdir  string

	SimklClientID         string
	SimklTokenFile        string
	SimklInterval         time.Duration // 0 disables the Simkl sync
	SimklRulesFile        string        // movies the collection rule handled (it acts once per movie)
	SimklBlocksFile       string        // titles the Simkl sync blocked in Seerr (simkl_blocks.go)
	SeerrURL              string
	SeerrAPIKey           string
	SeerrUserID           int           // Seerr user the blocklist entries are attributed to
	SeerrReconcile        time.Duration // reset orphaned "processing" TV records (seerr_reconcile.go); 0 disables
	SeerrUpgradeInterval  time.Duration // Seerr Video issues: better movie versions, other copies of bad episodes (seerr_upgrades.go, seerr_episodes.go); 0 disables
	SeerrUpgradeProfile   string        // Radarr quality profile for those searches
	SeerrUpgradeDays      int           // give up after this many days without a better release or another copy; 0 never
	SeerrUpgradeStateFile string
	PlexURL               string
	PlexCollection        string // Plex movie sections below this path are the collection (collection rule)

	QbtURL         string
	QbtUser        string
	QbtPass        string
	QbtCAFile      string        // PEM certificate(s) trusted for QBT_URL instead of the system roots
	SweepInterval  time.Duration // 0 disables the torrent sweep
	SweepRoot      string        // only torrents saved below this path are swept
	SweepSkipCats  []string      // categories managed elsewhere (Sonarr/Radarr remove their own torrents)
	SweepMaxRemove int           // refuse a sweep removing more than this many torrents and over half of them (missing mount)
	StallTimeout   time.Duration // Sonarr/Radarr torrents without data for this long are rejected; 0 disables
	StoppedTimeout time.Duration // the same for ones stopped before they finished; 0 disables
	StallStateFile string        // how long each torrent has gone without data (stalls.go)
	InternetCheck  []string      // TLS host:port, one of which answers while the internet works; empty: not checked (stalls.go)
	StatsInterval  time.Duration // refresh of the /metrics gauges (metrics.go); 0 disables

	WatchedPoll     time.Duration // poll the servers' watched marks (watched_poll.go); 0 disables
	WatchedLookback time.Duration // marks older than this are ignored
	WatchedMaxAge   time.Duration // a new mark older than this when first seen is a synced one and is ignored
	WatchedBurstMax int           // more new marks than this in one poll are held, not queued
	WatchedSeenFile string

	UpgradeInterval     time.Duration // upgrade search runs (upgrade.go); 0 disables
	UpgradeWindow       time.Duration // new episodes/movies are looked after this long
	UpgradeLateInterval time.Duration // after that, unwatched files below their cutoff are searched this often; 0 disables
	UpgradeFallback     time.Duration // without anything acceptable this long, the size floor (then 1080p) is relaxed
	UpgradeMaxSearches  int           // interactive searches per run (each queries every automatic indexer)
	UpgradeStateFile    string
	ImportMinMBPerMin   float64 // imports below this are counted, and groups that stay below it passed over (imports.go)
	GroupStatsFile      string

	DeleteRoots   []string // deletions only below these (the downloads share); see guard.go
	ProtectedDirs []string // never deleted in, in addition to the archive directories
}

// version is set by the release build (-ldflags "-X main.version=v1.2.3").
var version = "dev"

func main() {
	// Subcommands: "healthcheck" is the Docker healthcheck (the image has no shell or curl);
	// "archive-importer" is the separate archive writer, "archive-healthcheck" its healthcheck.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			var env settings
			port := env.getInt("PORT", 3333)
			if err := errors.Join(env.errs...); err != nil {
				log.Fatal(err)
			}
			os.Exit(healthcheck(port))
		case "archive-importer":
			if err := runArchiveImporter(context.Background()); err != nil {
				log.Fatal(err)
			}
			return
		case "archive-healthcheck":
			os.Exit(archiveImportHealthcheck())
		}
	}
	config, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	queue, err := LoadQueue(config.StateFile)
	if err != nil {
		log.Fatalf("Loading queue %s: %v", config.StateFile, err)
	}

	app := &App{Config: config, Queue: queue}
	if config.SonarrURL != "" {
		app.Sonarr = NewSonarr(config.SonarrURL, config.SonarrAPIKey)
	}
	if config.QbtURL != "" {
		if app.Qbt, err = NewQbittorrent(config.QbtURL, config.QbtUser, config.QbtPass, config.QbtCAFile); err != nil {
			log.Fatal(err)
		}
	}
	if config.RadarrURL != "" {
		app.Radarr = NewArr(config.RadarrURL, config.RadarrAPIKey)
	}
	if config.SeerrURL != "" && config.SeerrAPIKey != "" {
		app.Seerr = NewSeerr(config.SeerrURL, config.SeerrAPIKey, config.SeerrUserID)
	}
	if config.SimklClientID != "" && app.Seerr != nil {
		app.Simkl = NewSimkl(config.SimklClientID, config.SimklTokenFile)
	}
	if config.JellyfinURL != "" && config.JellyfinAPIKey != "" {
		app.Jellyfin = NewJellyfin(config.JellyfinURL, config.JellyfinAPIKey)
	}
	if config.PlexURL != "" {
		app.Plex = NewPlex(config.PlexURL, config.PlexCollection)
	}

	removeStandaloneStaging(config) // before the archive loops: copies killed by the last stop
	go loop(config.CheckInterval, func() { app.CheckUnmonitored(); app.Route(); app.ProcessDue(); app.ArchiveMovies() })
	if app.Qbt != nil && config.SweepInterval > 0 {
		go loop(config.SweepInterval, func() { app.Sweep(); app.CheckDownloads() })
	}
	if config.StatsInterval > 0 {
		go app.statsLoop(config.StatsInterval)
	}
	if app.Seerr != nil && app.Sonarr != nil && config.SeerrReconcile > 0 {
		go loop(config.SeerrReconcile, app.SeerrReconcile)
	}
	if app.Seerr != nil && (app.Radarr != nil || app.Sonarr != nil) && config.SeerrUpgradeInterval > 0 {
		go loop(config.SeerrUpgradeInterval, app.SeerrUpgrades)
	}
	if (app.Jellyfin != nil || app.Plex != nil) && config.WatchedPoll > 0 {
		go loop(config.WatchedPoll, app.WatchedPoll)
	}
	if (app.Sonarr != nil || app.Radarr != nil) && config.UpgradeInterval > 0 {
		go loop(config.UpgradeInterval, func() { app.CheckImports(); app.UpgradeSearch() })
	}
	if config.syncsSimkl() {
		go loopRetry(config.SimklInterval, 10*time.Minute, app.SimklSync)
	}

	log.Printf("curator %s listening on :%d (grace %s, dry run %v, sonarr %v, radarr %v, sweep %v, user folders %d, simkl %v, upgrades %v, movie deletion %v)",
		version, config.Port, config.GracePeriod, config.DryRun, app.Sonarr != nil, app.Radarr != nil,
		app.Qbt != nil && config.SweepInterval > 0, len(config.UserFolders), app.Simkl != nil, config.UpgradeInterval,
		config.MovieDeleteUsers)
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", config.Port), app.Routes()))
}

// healthcheck asks the running server's /healthz; 0 = healthy.
func healthcheck(port int) int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/healthz", port), nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, resp.Status)
		return 1
	}
	return 0
}

// loopRetry runs fn now and then every interval, or after retry if fn reports failure.
func loopRetry(interval, retry time.Duration, fn func() bool) {
	for {
		wait := interval
		if !fn() {
			wait = retry
		}
		time.Sleep(wait)
	}
}

// loop runs fn now and then every interval.
func loop(interval time.Duration, fn func()) {
	for {
		fn()
		time.Sleep(interval)
	}
}

// loadConfig reads the settings. The error names every number, duration and yes/no setting and every
// USER_FOLDERS and WATCHERS entry that can't be read or is out of range: a guessed value or dropped entry could delete more, or
// sooner, than its owner wants.
// A DELETE_ROOTS or PROTECTED_DIRS that names no usable folder is an error too.
func loadConfig() (Config, error) {
	var env settings
	c := Config{
		Port:          env.getInt("PORT", 3333),
		OutputDir:     getEnv("OUTPUT_DIR", ""), // marker files are optional (the old Tautulli-era "watched" folder)
		StateFile:     getEnv("STATE_FILE", "/data/pending.json"),
		GracePeriod:   env.getDuration("GRACE_PERIOD", 24*time.Hour),
		CheckInterval: env.getInterval("CHECK_INTERVAL", 5*time.Minute),
		DryRun:        env.getBool("DRY_RUN", false),
		Debug:         env.getBool("DEBUG", false),

		SonarrURL:            strings.TrimRight(getEnv("SONARR_URL", ""), "/"),
		SonarrAPIKey:         getEnv("SONARR_API_KEY", ""),
		DeleteTag:            getEnv("DELETE_TAG", "delete-after-watch"),
		ArchiveTag:           getEnv("ARCHIVE_TAG", "archive"),
		ArchiveDir:           getEnv("ARCHIVE_DIR", "/archive"),
		AnimeArchiveDir:      getEnv("ANIME_ARCHIVE_DIR", ""),
		MovieArchiveDir:      getEnv("MOVIE_ARCHIVE_DIR", ""),
		MovieArchiveTag:      getEnv("MOVIE_ARCHIVE_TAG", "archive"),
		MovieArchiveHostPath: getEnv("MOVIE_ARCHIVE_HOST_PATH", "/volume1/Video/Movies"),
		MergeStateFile:       getEnv("MERGE_STATE_FILE", "/data/merges.json"),
		ArchiveWaitStateFile: getEnv("ARCHIVE_WAIT_STATE_FILE", "/data/archive-waits.json"),
		JellyfinURL:          strings.TrimRight(getEnv("JELLYFIN_URL", ""), "/"),
		JellyfinAPIKey:       getEnv("JELLYFIN_API_KEY", ""),
		JellyfinArchiveUsers: splitList(getEnv("JELLYFIN_ARCHIVE_USERS", "")),
		MovieDeleteUsers:     splitList(getEnv("MOVIE_DELETE_USERS", "")),
		ArchiveShows:         splitList(getEnv("ARCHIVE_SHOWS", "")),
		DeleteShows:          splitList(getEnv("DELETE_SHOWS", "")),
		SearchDirs:           splitList(getEnv("SEARCH_DIRS", "")),

		RadarrURL:    strings.TrimRight(getEnv("RADARR_URL", ""), "/"),
		RadarrAPIKey: getEnv("RADARR_API_KEY", ""),
		UserFolders:  env.getMap("USER_FOLDERS"),
		Watchers:     env.getMap("WATCHERS"),
		TVSubdir:     getEnv("TV_SUBDIR", "tv"),
		MovieSubdir:  getEnv("MOVIE_SUBDIR", "movies"),

		SimklClientID:         getEnv("SIMKL_CLIENT_ID", ""),
		SimklTokenFile:        getEnv("SIMKL_TOKEN_FILE", "/data/simkl.json"),
		SimklInterval:         env.getDuration("SIMKL_INTERVAL", 6*time.Hour),
		SimklRulesFile:        getEnv("SIMKL_RULES_FILE", "/data/simkl-rules.json"),
		SimklBlocksFile:       getEnv("SIMKL_BLOCKS_FILE", "/data/simkl-blocks.json"),
		SeerrURL:              strings.TrimRight(getEnv("SEERR_URL", ""), "/"),
		SeerrAPIKey:           getEnv("SEERR_API_KEY", ""),
		SeerrUserID:           env.getInt("SEERR_USER_ID", 1),
		SeerrReconcile:        env.getDuration("SEERR_RECONCILE_INTERVAL", 24*time.Hour),
		SeerrUpgradeInterval:  env.getDuration("SEERR_UPGRADE_INTERVAL", 15*time.Minute),
		SeerrUpgradeProfile:   getEnv("SEERR_UPGRADE_PROFILE", "4K preferred"),
		SeerrUpgradeDays:      env.getInt("SEERR_UPGRADE_DAYS", 14),
		SeerrUpgradeStateFile: getEnv("SEERR_UPGRADE_STATE_FILE", "/data/seerr-upgrades.json"),
		PlexURL:               strings.TrimRight(getEnv("PLEX_URL", ""), "/"),
		PlexCollection:        getEnv("PLEX_COLLECTION_ROOT", "/volume1/Video"),

		QbtURL:         strings.TrimRight(getEnv("QBT_URL", ""), "/"),
		QbtUser:        getEnv("QBT_USER", ""),
		QbtPass:        getEnv("QBT_PASS", ""),
		QbtCAFile:      getEnv("QBT_CA_FILE", ""),
		SweepInterval:  env.getDuration("SWEEP_INTERVAL", 15*time.Minute),
		SweepRoot:      getEnv("SWEEP_ROOT", "/downloads"),
		SweepSkipCats:  splitList(getEnv("SWEEP_SKIP_CATEGORIES", "sonarr,radarr")),
		SweepMaxRemove: env.getInt("SWEEP_MAX_REMOVE", 5),
		StallTimeout:   env.getDuration("STALL_TIMEOUT", 12*time.Hour),
		StoppedTimeout: env.getDuration("STOPPED_TIMEOUT", 24*time.Hour),
		StallStateFile: getEnv("STALL_STATE_FILE", "/data/stalls.json"),
		InternetCheck:  env.getHosts("INTERNET_CHECK"),
		StatsInterval:  env.getDuration("STATS_INTERVAL", 2*time.Minute),

		WatchedPoll:     env.getDuration("WATCHED_POLL_INTERVAL", 10*time.Minute),
		WatchedLookback: env.getDuration("WATCHED_LOOKBACK", 48*time.Hour),
		WatchedMaxAge:   env.getDuration("WATCHED_MAX_AGE", 4*time.Hour),
		WatchedBurstMax: env.getInt("WATCHED_BURST_MAX", 25),
		WatchedSeenFile: getEnv("WATCHED_SEEN_FILE", "/data/watched-seen.json"),

		UpgradeInterval:     env.getDuration("UPGRADE_INTERVAL", 10*time.Minute),
		UpgradeWindow:       env.getDuration("UPGRADE_WINDOW", 14*24*time.Hour),
		UpgradeLateInterval: env.getDuration("UPGRADE_LATE_INTERVAL", 7*24*time.Hour),
		UpgradeFallback:     env.getDuration("UPGRADE_FALLBACK", 48*time.Hour),
		UpgradeMaxSearches:  env.getInt("UPGRADE_MAX_SEARCHES", 6),
		UpgradeStateFile:    getEnv("UPGRADE_STATE_FILE", "/data/upgrades.json"),
		ImportMinMBPerMin:   float64(env.getInt("IMPORT_MIN_MB_PER_MIN", 12)),
		GroupStatsFile:      getEnv("GROUP_STATS_FILE", "/data/groups.json"),

		DeleteRoots:   env.getFolders("DELETE_ROOTS", "/downloads", notRoot, "one or more folders other than /"),
		ProtectedDirs: env.getFolders("PROTECTED_DIRS", "", filepath.IsAbs, "one or more absolute paths such as /downloads/keep"),
	}
	if len(c.SearchDirs) == 0 {
		c.SearchDirs = folderValues(c.UserFolders)
	}
	if len(c.JellyfinArchiveUsers) > 0 { // without Jellyfin, movies marked ♥ would be deleted instead of archived
		env.require("JELLYFIN_URL", c.JellyfinURL, "JELLYFIN_ARCHIVE_USERS")
		env.require("JELLYFIN_API_KEY", c.JellyfinAPIKey, "JELLYFIN_ARCHIVE_USERS")
	}
	// Only a server curator contacts anyway is checked by default, never a new one (owner 2026-12-24, CUR-87).
	if getEnv("INTERNET_CHECK", "") == "" && c.syncsSimkl() {
		c.InternetCheck = []string{simklServer}
	}
	return c, errors.Join(env.errs...)
}

// syncsSimkl reports whether the Simkl sync is set up and on.
func (c Config) syncsSimkl() bool {
	return c.SimklClientID != "" && c.SeerrURL != "" && c.SeerrAPIKey != "" && c.SimklInterval > 0
}

// folderValues returns the distinct USER_FOLDERS base folders, sorted: the SEARCH_DIRS default.
func folderValues(m map[string]string) []string {
	var out []string
	for _, v := range m {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// settings reads typed settings and collects an error for each that can't be read or is out of range. Unset or empty means the default.
type settings struct{ errs []error }

func (s *settings) getInt(key string, defaultValue int) int {
	return readSetting(s, key, defaultValue, atLeast(0, strconv.Atoi), "a whole number such as 5, not negative")
}

func (s *settings) getDuration(key string, defaultValue time.Duration) time.Duration {
	return readSetting(s, key, defaultValue, atLeast(0, time.ParseDuration), "a duration such as 30m or 168h (7 days; there is no unit for days), not negative")
}

// getInterval reads the pause of a loop that can't be switched off: 0 would run it without a pause.
func (s *settings) getInterval(key string, defaultValue time.Duration) time.Duration {
	return readSetting(s, key, defaultValue, atLeast(time.Second, time.ParseDuration), "a duration of 1s or more, such as 5m")
}

func (s *settings) getBool(key string, defaultValue bool) bool {
	return readSetting(s, key, defaultValue, parseBool, "true or false")
}

// getFolders reads "/a,/b". A value that names no folder, such as ",", or one that valid refuses is an error.
func (s *settings) getFolders(key, defaultValue string, valid func(string) bool, want string) []string {
	value := getEnv(key, defaultValue)
	if value == "" {
		return nil
	}
	folders := splitList(value)
	if len(folders) == 0 || slices.ContainsFunc(folders, func(f string) bool { return !valid(f) }) {
		s.errs = append(s.errs, fmt.Errorf("invalid setting %s=%q: use %s, separated by commas", key, value, want))
		return nil
	}
	return folders
}

// notRoot refuses "/" as a DELETE_ROOTS folder: it contains every path, so curator could delete anywhere.
func notRoot(folder string) bool {
	return filepath.Clean(folder) != "/"
}

// getMap reads "a=x,b=y". Every entry needs a name and a value; a trailing "/" is cut from the value.
func (s *settings) getMap(key string) map[string]string {
	m := map[string]string{}
	for _, entry := range splitList(os.Getenv(key)) {
		name, value, _ := strings.Cut(entry, "=")
		name, value = strings.TrimSpace(name), strings.TrimRight(strings.TrimSpace(value), "/")
		if name == "" || value == "" {
			s.errs = append(s.errs, fmt.Errorf("invalid entry %q in setting %s: use name=value, separated by commas", entry, key))
			continue
		}
		m[name] = value
	}
	return m
}

// require reports key as missing when its value is empty, though the setting neededBy can't work without it.
func (s *settings) require(key, value, neededBy string) {
	if value == "" {
		s.errs = append(s.errs, fmt.Errorf("missing setting %s: %s needs it", key, neededBy))
	}
}

// getHosts reads a comma-separated list of host:port; 0 means none.
func (s *settings) getHosts(key string) []string {
	return readSetting(s, key, nil, parseHosts, "host:port, separated by commas, or 0")
}

func readSetting[T any](s *settings, key string, defaultValue T, parse func(string) (T, error), want string) T {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}
	v, err := parse(value)
	if err != nil {
		s.errs = append(s.errs, fmt.Errorf("invalid setting %s=%q: use %s", key, value, want))
		return defaultValue
	}
	return v
}

// atLeast makes parse refuse values below lowest.
func atLeast[T cmp.Ordered](lowest T, parse func(string) (T, error)) func(string) (T, error) {
	return func(value string) (T, error) {
		v, err := parse(value)
		if err == nil && v < lowest {
			err = strconv.ErrRange
		}
		return v, err
	}
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	}
	return false, strconv.ErrSyntax
}

func parseHosts(s string) ([]string, error) {
	if s == "0" {
		return nil, nil
	}
	hosts := splitList(s)
	if len(hosts) == 0 {
		return nil, strconv.ErrSyntax
	}
	for _, h := range hosts {
		if host, port, err := net.SplitHostPort(h); err != nil || host == "" || port == "" {
			return nil, strconv.ErrSyntax
		}
	}
	return hosts, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
