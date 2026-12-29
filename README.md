# curator

Looks after a self-hosted media library (Plex/Jellyfin, Sonarr/Radarr, qBittorrent, Seerr): house rules for
media after it has been watched (delete or archive), download health, upgrade search, import quality checks and
Simkl/Seerr list sync. A single Go binary with no dependencies. Named plex-clean until v2.14 (image
`mallox/plex-clean`); metrics were renamed from `plexclean_*` to `curator_*` in v2.15.0.

1. **Watched events** come from Plex webhooks (`media.scrobble`, needs Plex Pass) and the Jellyfin
   [Webhook plugin](https://github.com/jellyfin/jellyfin-plugin-webhook) (Playback Stop, played to completion).
   No Tautulli needed. Every watched item is logged, and optionally gets a marker file in `OUTPUT_DIR`.
   A "movie" whose title is a release name (`Show S17E01 ...`) counts as that episode, from the webhooks and the
   watched poll, also without `MOVIE_DELETE_USERS`: loose episode files in a download folder show up as movies in
   Jellyfin's mixed libraries and Plex movie libraries. So does a Jellyfin `Video`, or an `Episode` without a series,
   with such a title. With any other title these two are logged (and get their marker file) when the webhook reports
   them, but never count as a movie: Jellyfin lists a film's extras as `Video`, often with the film's title and year.
   An episode's extra is a `Video` too, named after the episode, and doesn't count as the episode: curator goes by the
   title's ending (`-behindthescenes`, `-deleted`, `-sample` and Jellyfin's other extra suffixes) and by what Jellyfin
   says about the item. For a webhook it asks Jellyfin, if configured, with the payload's `ItemId` and `UserId`; without
   an answer the `Video` isn't queued (logged), and the watched poll queues it later if it is a loose episode.
   **Watched poll** (every `WATCHED_POLL_INTERVAL`): webhooks get lost (a client reports a wrong stop position, the
   container restarts), so curator also asks the servers which episodes are *marked* watched: every Jellyfin user,
   and the Plex owner account (other Plex accounts rely on the webhook). Marks since `WATCHED_LOOKBACK` it hasn't
   seen are queued with their watch time; an episode marked watched by hand counts too. On Plex only a
   finished viewing counts: an item stopped halfway, also when watching it again, waits until it is finished. A mark that is already older than `WATCHED_MAX_AGE` when it first appears was synced from the other server (WatchState copies the original date, and has copied wrong marks) and is only logged. Safeguards: the first run
   only records the current marks (for each server, until it has answered one poll without an error: a server that is
   down at the start gets its first run later), and more than `WATCHED_BURST_MAX` new marks in one poll (a mass sync, e.g. by
   WatchState) are logged as held instead of queued (`curator_watched_poll_held_total`). Known marks are kept in
   `WATCHED_SEEN_FILE`; a damaged file is logged and handled like a first run.
2. **Episodes (and movies, see below) wait a grace period** (default 24 h) in a persistent queue, so you can rewatch or catch up.
   Watching the same episode again, or in the other server, doesn't restart the clock.
3. **Then the show's rule applies:**
   - Shows managed by **Sonarr** use tags: `delete-after-watch` deletes the episode file through Sonarr;
     `archive` copies it into the show's folder in `ARCHIVE_DIR` first (`ANIME_ARCHIVE_DIR` for anime series): flat, no
     season folders, Sonarr's quality suffix dropped; the folder is the one Plex already has for the show's TVDB id
     (of several, the first that exists in the archive, those below `PLEX_COLLECTION_ROOT` before others),
     else one with the same normalised name (and no other year), else Sonarr's folder name. Subtitle files next to the
     episode with its name (`<episode>.en.srt`) are archived too, under the archived episode's name (also for files found by name, below); a different file of
     that name in the archive is never overwritten: the copy fails and the episode stays (see "When it fails"). Both tags
     unmonitor the episode before the delete, so Sonarr won't fetch it again; while that fails, the file stays.
     A series refresh in Sonarr at that moment can monitor it again, so for half an hour curator reads the episode back
     every `CHECK_INTERVAL` and unmonitors it again, once (log `probably a series refresh`).
     A file with two episodes (`S01E01-E02`) goes once either is watched, and both are unmonitored.
     A file that is already in an archive folder or in `PROTECTED_DIRS` stays as it is: not copied again, deleted or
     unmonitored (log `already in the archive`).
     If Sonarr has no file for the episode (downloaded by an RSS rule before the show moved to Sonarr), the tag of a monitored show applies to the file found by name, as below
     (unmonitored shows, e.g. added by an import list, are left alone). Before a file found by name goes, by tag or by the lists
     below, curator unmonitors its episodes in Sonarr, all those the file name covers, and reads them back the same way;
     while that fails, the file stays. An episode for which Sonarr has another file stays monitored.
   - Shows **not in Sonarr** (e.g. downloaded by qBittorrent RSS rules) can be listed in `ARCHIVE_SHOWS` or
     `DELETE_SHOWS`. Their file is found in `SEARCH_DIRS` by release name (`Show.Name.S14E10...`, `1x10`, `S21E1085`, or a year as the season: `S2009E05`, `2009x05`, also with a version, `S01E05v2`;
     a file with several episodes, `S14E01-E02`, `S14E01E02` or `S14E01-02`, goes once any of them is watched),
     or by its folder if the file name has no show name (`Show S01/S01E02.mkv`; only a year, a season or release
     details may follow the name there, else the file is kept);
     archive moves it to `ARCHIVE_DIR/<show>/` keeping its name (minus a Sonarr quality suffix). These name rules also apply to a show Sonarr
     knows but has no file or tag for (e.g. added by an import list while an RSS rule downloads it).
   - Show names are compared without punctuation and accents, since release names leave them out: `Pokémon` finds
     `Pokemon.S01E01`. `Love & Death` finds `Love.and.Death.S01E01` and `Love.Death.S01E01`; `Love and Death` doesn't find the latter.
   - **Shows with the same name** ("One Piece" and "One Piece (2023)") are told apart by the year in the name, in
     Sonarr, in the name rules and in file names. A year may be missing on one side if only one show has the name; two
     different years never match. So if Sonarr has another show with the name, an `ARCHIVE_SHOWS`/`DELETE_SHOWS` entry
     needs the year: `One Piece (2023)`; without it, it is ignored and Sonarr's tag, if any, applies. When it
     stays unclear which show was watched, the file is kept and the log says `can't tell which show this is` (Sonarr),
     `not using it` (name rules) or `may be of another show` (files).
   - **Samples** among files found by name are never archived. A sample is a video in a `Sample` folder, or one with
     `sample` after the episode number in its name when another video of the episode is at least as large. It is
     deleted from the downloads with the episode, archived or deleted, so the torrent sweep (step 6) can remove the
     torrent. An episode with "sample" in its title is archived as usual. When archiving finds only a video in a
     `Sample` folder, the file stays, the log says so and the episode leaves the queue.
   - Anything else is left alone.
   - **An episode that is playing** when it comes due waits until playback ends, like a movie (below), also while Plex
     or Jellyfin, if configured, doesn't answer that check. One that starts playing during the copy to the archive is
     deleted from the downloads later.
   - **An episode Sonarr is downloading again** when it comes due, such as a better copy, waits until that is imported:
     unmonitoring doesn't stop a running download, so the watched episode would come back. The new file is then deleted
     or archived. For a file with two episodes a download of either counts. When the download leaves Sonarr's queue
     without an import, or makes no progress for 3 days (log `no longer waiting for it`), the file that is there is
     handled. A file found by name waits too while Sonarr downloads its own copy of any episode the file name covers.
     After the import both go, by the rule that applied before it (the lists win over the tag); when archiving, the
     archive gets Sonarr's file, and the one found by name only if it has an episode Sonarr has no file for.
   - **An episode to be archived by its Sonarr tag** also waits while Plex, if configured, can't list its library:
     without the show's folder there it could end up in a second one. It is neither copied nor deleted, and the log
     says `can't tell the show's folder in Plex`.
   - **Movies** (with `MOVIE_DELETE_USERS`, v2.18): a watched Radarr movie in one of these users' folders is deleted
     through Radarr after the grace period, files and all, with an import exclusion so nothing fetches it again (log
     `watched, not archived: deleted …`, `curator_actions_total{action="movie_deleted"}`). Kept: movies tagged
     `MOVIE_ARCHIVE_TAG` or ♥'d by `JELLYFIN_ARCHIVE_USERS` (they go to the archive, step 7, which also says how a ♥ is matched), movies Radarr doesn't
     manage (the archive), other users' folders, and a movie that is playing when it comes due (also while Plex or
     Jellyfin, if configured, doesn't answer that check: it waits until both do, however long). Movies are matched by
     TMDB id (Jellyfin's `Provider_tmdb` with "send all properties", Plex guids), else by title (compared like show names) and year (the one in
     the title, `Runner (2001)`, if the server gives none). Queued movies
     count as watched for the upgrade search. The watched poll queues real movies only then.
     Another copy Radarr is still downloading is removed from its queue and qBittorrent with the movie: without the
     movie Radarr could never import it. A download saved outside `DELETE_ROOTS`, or that isn't in qBittorrent
     (`QBT_URL`), is left alone (log `leaving its download`) and the movie goes. While Radarr or qBittorrent doesn't
     answer, or the download can't be removed, the movie stays for the next check.
   - **Only the owner's viewing deletes** (`WATCHERS`): a file in a user's folder (`USER_FOLDERS`) is deleted only after
     that user watched it, and the grace period counts from their viewing; someone else's viewing keeps it (logged as
     `keeping … watched only by …`, metric `curator_actions_total{action="kept_not_owner"}`). An item
     that another account finishes while the cleanup is keeping it stays queued for the next check. `WATCHERS` maps the
     accounts that report viewings to `USER_FOLDERS` keys: Jellyfin user names, Plex account titles (webhook) and
     `owner` (the Plex poll). Archiving (keeps a copy), files outside every user folder and queue entries from before
     v2.17 keep the old rule (any viewing counts), as does everything while `WATCHERS` is empty.
   - **When it fails**: an item that can't be handled (e.g. the archive refuses the copy) is tried again every
     `CHECK_INTERVAL`, 24 times, then dropped from the queue and its file stays (log `giving up`,
     `curator_actions_total{action="cleanup_gave_up"}`). Checks while Sonarr, Radarr, Jellyfin or the archive importer
     isn't answering (no connection, timeout, 5xx), or while Plex can't list its library, don't count: the item waits
     until the app is back. A 500 to the delete itself does count.
4. **Per-user folders**: Seerr tags each request with the requester (`2-alice`). With `USER_FOLDERS`
   (`2-alice=/downloads/alice,1-mallox=/downloads/ravi`; keys are Seerr's tag labels `<user id>-<name>`):
   - shows and movies carrying a mapped user's tag are moved through Sonarr/Radarr (`moveFiles=true`) into that user's
     `<folder>/tv` or `<folder>/movies`, from a default folder such as `/downloads/tv` or another user's folder;
   - a tag means the key with the same number and name (`2 - alice` from older Seerr versions is `2-alice`), so
     `2-alex` and `5-alex` are two people. The name alone counts only for a key without a number: `alex` takes the tag
     of any alex who has no key of their own. A tag with another number (`3-alex` with only `2-alex` set) is treated as
     an unmapped user's. `WATCHERS` and `MOVIE_DELETE_USERS` are matched to keys the same way; a plain `alex` there
     means `2-alex` only while no other key has that name, otherwise it means nobody and the files stay;
   - those in the archive folders or `PROTECTED_DIRS` are never moved, whatever their tag;
   - shows and movies without a user tag that sit in a user's folder (added or imported directly) get that user's
     tag, so everything ends up tagged by owner. One with the tag of a user who has no key keeps only that tag and
     stays where it is until that user gets a key.
   - one user's folder may lie inside another's (`1-mallox=/downloads,2-alice=/downloads/alice`): the innermost folder
     that contains a file decides whose it is, for deleting after watching too. If two users have the same folder, the
     first key in alphabetical order owns its files.
   Runs on Sonarr/Radarr "Connect" webhooks (`POST /sonarr`, `/radarr`, e.g. On Series/Movie Add) and every
   `CHECK_INTERVAL`. Items without a mapped user's tag outside the user folders are never touched.
5. **Simkl sync** (every `SIMKL_INTERVAL`): keeps Seerr and Radarr in line with the owner's Simkl lists.
   - Seerr blocklist (hidden from discovery and cannot be requested): dropped movies and dropped shows/anime. Shows being
     watched, on hold or completed stay requestable (their next seasons too), and completed movies remain requestable;
     blocks from earlier policies are removed without changing Simkl history. Titles Sonarr/Radarr manage are skipped.
     Simkl lists anime seasons as separate titles that can share one TMDB ID: such a show is blocked only when all its
     listed seasons are dropped. Anime films neither block nor unblock anything, because Simkl gives some the film's
     TMDB ID and others the parent show's.
   - A title curator blocked is unblocked once it is on no Simkl list any more. `SIMKL_BLOCKS_FILE` remembers which ones
     those are; titles blocked by hand in Seerr, or by curator before it had the file (or after the file is lost), stay
     blocked until they are requestable on a Simkl list again. When Simkl's answer has no titles or can't be read,
     nothing is unblocked for this reason.
   - When Seerr doesn't answer a blocklist change or answers with an error of its own (5xx), the sync handles the other
     titles and the collection rule, and tries again 10 minutes later. A title Seerr refuses (4xx) waits for the next
     regular sync.
   - The collection is Plex's movie sections below `PLEX_COLLECTION_ROOT` (Plex matches the curated library far
     better than Jellyfin) plus whatever Seerr reports as available.
   - A cinema watch does not unmonitor a wanted movie: watched history is independent of requests.
   - Collection rule: a wanted movie Seerr already reports as available (Jellyfin library) gets a Radarr exclusion
     (and is unmonitored if Radarr waits for it), so Radarr's Simkl import list doesn't fetch a second copy.
   - The collection rule acts once per movie (`SIMKL_RULES_FILE` remembers it): a movie the owner monitors again in
     Radarr, or whose exclusion they delete, stays that way. Without the file, existing unmonitored movies and
     exclusions count as handled. When the file or Radarr's exclusions can't be read, the rule changes nothing, leaves
     the file as it is and tries again 10 minutes later. Each movie is saved to the file before it's changed in Radarr;
     when saving fails, the rule stops there and also tries again 10 minutes later.
   - When Plex or Seerr doesn't answer, or Seerr can't reach TMDB, the rule handles the movies it could check and
     tries again 10 minutes later. Titles Seerr can't look up while TMDB works (TMDB removed them, for example) are
     skipped until the next regular sync, even when that is every wanted movie.
   - When Radarr doesn't answer an exclusion or unmonitor change or answers with an error of its own (5xx), the rule
     handles the other movies and tries again 10 minutes later. A movie Radarr refuses (4xx) waits for the next regular
     sync.
   - Auth: Simkl OAuth2 token file (`SIMKL_TOKEN_FILE`, from a one-time device login), renewed with its refresh
     token a day before it expires.
6. **Torrent sweep** (formerly qbittorrent-cleaner): every `SWEEP_INTERVAL`, completed torrents whose videos
   are all gone are removed from qBittorrent, with whatever else is left of them (`.nfo`, subtitles). A season pack
   stays until its last episode is gone; a torrent without a video stays until all its files are gone. Files not
   selected for download don't count, and a file that can't be checked counts as still there. Torrents qBittorrent is
   moving and unfinished ones, also those stopped by an error, are left alone, because their files may be in another
   folder or under a temporary name; one that qBittorrent reports as "missing files" is checked. It checks each
   torrent's own save path, skips categories managed by Sonarr/Radarr, and refuses to run if the downloads share
   looks unmounted or if more than `SWEEP_MAX_REMOVE` torrents, and over half of them, look deleted at once.
7. **Movies into the archive**: a Radarr movie tagged `MOVIE_ARCHIVE_TAG` (default `archive`), or marked as favourite
   (♥) in Jellyfin by one of `JELLYFIN_ARCHIVE_USERS`, is copied with its
   subtitles (`<movie file name>.srt`, `<movie file name>.en.srt`) into `MOVIE_ARCHIVE_DIR` (one flat folder), then deleted in Radarr with its download files and an import
   exclusion. Archive name: `Title (Year) [Label]…` with labels for the edition and a dubbed language (neither English
   nor the original); a quality label (`[4K]`, `[1080p]`, `[720p]`, `[SD]`) only when that name already exists,
   numbered when the name with the label exists too (`[SD 2]`, `[SD 3]`). A film
   of a series the archive numbers (the Plex collection named like the TMDB collection, e.g. `Mission Impossible 7 -
   Dead Reckoning (2023)`) continues the numbering when it's newer than all of them (`Mission Impossible 8 - The Final
   Reckoning`). The number is the film's place by year among all films Radarr lists for the collection, so a film
   missing in the archive still counts. The official title stays when it has a number itself (`Toy Story 4`), or when
   the place isn't certain: Radarr doesn't answer or doesn't list the film, another film of the collection is from the
   same year, or the archive's highest number doesn't match that count. Another version of a film already in the archive is merged into one Jellyfin item once Jellyfin has
   scanned it (`/Videos/MergeVersions`; Jellyfin groups versions by itself only in per-movie folders); curator tries
   for a day, also across restarts (`MERGE_STATE_FILE`). A file of the
   same name but different size stops it (nothing is overwritten). When a subtitle copy or the removal from Radarr
   fails, the next check tries again and keeps the copy already in the archive (same content, whatever its name)
   instead of adding a second one. A movie that is playing waits for a later check, also while Plex or Jellyfin, if
   configured, doesn't answer whether it is; one that starts playing during the copy is removed from Radarr later.
   A movie also waits, neither copied nor deleted, while Plex, if configured, can't list its library: its name in a
   numbered series and the merge in Jellyfin depend on it (log `can't tell its series in Plex` or `can't tell whether
   Plex has it already`).
   While Radarr is downloading another copy of the movie, such as a better one, the movie waits too: the archive gets
   the new file after its import, or the present one when the download leaves Radarr's queue without an import. After
   3 days without progress (log `no longer waiting for it`; kept across restarts in `ARCHIVE_WAIT_STATE_FILE`) the
   present file is archived and the download removed as for watched movies (step 3). A download that starts during the
   copy is removed the same way. When Radarr doesn't answer, the movie waits.
   Checked every `CHECK_INTERVAL`. A ♥ is matched to Radarr's movie by TMDB id. If Jellyfin has none for it, the file
   name counts, then title and year (a year only one side knows is ignored). If such a ♥ fits several movies, none of
   them is archived for it or deleted after watching: the log names the favourite (`could mean several movies in
   Radarr`), and watched ones stay queued until you identify it in Jellyfin.
8. **Download health** (with the sweep): Sonarr/Radarr downloads that will never import are removed from qBittorrent
   through the app's queue, blocklisted, and searched again: fakes (an executable or archive instead of a video,
   nothing importable), torrents without any data for `STALL_TIMEOUT`, and torrents stopped before they finished
   (`stoppedDL`, `pausedDL`) for `STOPPED_TIMEOUT`. A torrent tagged `keep` in qBittorrent is never
   rejected as stalled or stopped. At most `SWEEP_MAX_REMOVE` per run.
   Only time curator saw counts towards the two timeouts: the time between two checks in a row that both found the
   torrent downloading (for `STALL_TIMEOUT`) or both found it stopped (for `STOPPED_TIMEOUT`). Time in qBittorrent's
   queue, time while curator was off, time while qBittorrent didn't answer or was `disconnected` (no network interface
   or VPN), and time while the internet was down doesn't count, but doesn't clear the count either. New data starts it
   again, and so does stopping or resuming the torrent. qBittorrent doesn't report an internet outage behind the router,
   so curator itself opens a TLS connection to the `INTERNET_CHECK` hosts at each check (nothing is requested); the
   internet is up when one of them answers. By default that is Simkl's server, and only with the Simkl sync on: without
   it, set `INTERNET_CHECK`, or time in such an outage counts. It uses curator's own connection, not qBittorrent's VPN.
   A download the app can't check for being a sample ("Unable to determine if file is a sample") stays in its queue:
   the file may be fine. So does one with a sample next to a video that wasn't imported for another reason (a full
   disk, say), and a season pack of which some episodes were imported: samples get a download rejected only when the
   app reports every file it didn't import as a sample and imported none.
   A download that reports nothing importable but whose video is already gone from the downloads folder was moved by
   an import that failed halfway (e.g. Sonarr's `database is locked` on a busy disk): it is not blocklisted; the series
   or movie is rescanned so the app picks up the file, and the queue entry is dropped without searching again.
   Not for fakes that only look like that: a torrent whose output path is an executable/archive, or that completed
   with 0 bytes because qBittorrent skipped its only (excluded) file, is rejected and blocklisted (v2.15.1).
9. **Seerr orphans** (daily, `SEERR_RECONCILE_INTERVAL`): Seerr TV records stuck in "processing" whose series is no
   longer in Sonarr (by TVDB and TMDB ID), with no request and nothing available, are reset (`DELETE /api/v1/media/<id>`;
   files untouched). Seerr's own scan skips records created from TMDB alone, which otherwise stay processing forever and
   block requests for new seasons. Skipped when Sonarr reports no series; at most 50 resets per run.

10. **Upgrade search** (every `UPGRADE_INTERVAL`): Sonarr and Radarr only see new releases through RSS, and the sources
   with the best ones (aggregators) have none. curator searches for episodes aired and movies added/available within
   `UPGRADE_WINDOW` that are missing or below their profile's cutoff (format score or quality), and for older missing
   ones daily: every 30 min for the first 6 h, hourly until 2 days, then every 6 h.
   After the window, files still below the cutoff are searched every `UPGRADE_LATE_INTERVAL` until they are watched
   (movies wait while Jellyfin can't say which ones were played), so a 4K release that comes late still replaces a
   1080p one. It grabs the app's first approved
   release (the app's own ranking). With no file and nothing approved after `UPGRADE_FALLBACK`, the requirement is
   relaxed: the best release rejected only for the size floor, else the best one a resolution step below the lowest
   the profile allows (720p for a 1080p profile, 1080p for a 4K-only one). When the app refuses a grab (the indexer no
   longer has the release, for example), curator tries the next release that qualifies, at most 5 per search; if all are
   refused, the next search comes after the usual interval. Watched items (pending queue,
   Jellyfin played marks, episodes unmonitored in the last half hour; a file with two episodes, `S01E01-E02`, counts as watched once either is) and files playing
   in Jellyfin/Plex are skipped (while one of them doesn't answer: every item that has a file; missing ones are
   still searched); at most `UPGRADE_MAX_SEARCHES` per run. Files in the archive folders or `PROTECTED_DIRS` are never
   searched for, because the app deletes the old file when it imports a better one.
   Any Jellyfin user's played mark counts. A movie is matched like a ♥ (step 7): by TMDB id, else by file name, else by
   title and year; when a mark fits several movies, none of them that has a file is searched. An episode is matched by
   show and number; a loose file without a series (also one Jellyfin lists as a movie or video) counts when its title is
   a release name (`Show S17E01 …`). Extras don't count.
   When Sonarr or Radarr can't be read (for episodes also Jellyfin), its items wait for the next run and keep their
   schedule; the other app's are searched as usual. When one doesn't answer the search or a grab
   for an item, no other release is tried and that item is tried again after 30 minutes, then after twice as long each time it fails again, never later than its usual
   interval. Any other error waits the usual interval.
11. **Import checks** (with the upgrade search): every file imported within `UPGRADE_WINDOW` is measured in MB per
   minute of runtime (`/metrics`). A file whose picture is smaller than its quality claims (a "1080p" that is 720p) has
   the grab it came from marked failed, so the app blocklists it and searches again; a newer grab still downloading is
   left alone, and a movie file imported by hand marks none. For a file in the archive folders or `PROTECTED_DIRS` no grab
   is marked either: the replacement would delete it. Each release group's measured MB/min (last 20 files) is
   kept; the upgrade search tries approved releases of groups whose median stays under `IMPORT_MIN_MB_PER_MIN` only
   after those of all other groups.

   An episode file imported by hand marks no grab, neither here nor for a reported bad episode (12), even when
   Sonarr takes another copy still downloading for its source.

12. **Better versions through Seerr** (every `SEERR_UPGRADE_INTERVAL`): a movie already in the library shows as
   available in Seerr (and Moonfin etc.), so it can't be requested again. Reporting a **Video** issue on it (any text)
   asks for a better version: curator puts the movie (back) into Radarr unmonitored with `SEERR_UPGRADE_PROFILE`, the
   archive tag and the reporter's user tag (lifting the import exclusion of an archived film), searches, and grabs the
   first release Radarr approves that beats the best existing version (Jellyfin's archive copies and Radarr's file): a
   higher resolution, or the same at 1.5x the size. When Radarr refuses the grab, the next release that qualifies is
   tried, at most 5 per search; if all are refused, curator searches again a day later. When Radarr doesn't answer the
   grab, no other release is tried, because the download may have started: the next run first looks for it (in Radarr's
   queue, as the movie's new file, or by the movie having left Radarr) and goes on as after any other grab; without a sign
   of it, curator searches again. The archive
   step then copies it next to the old version (nothing in the archive is replaced) and Jellyfin merges them. A movie Radarr already has keeps its tags: without the archive tag
   or a ♥ of `JELLYFIN_ARCHIVE_USERS` (step 7) it stays in Radarr, and the new file replaces the old one there.
   If its file in Radarr is itself in the archive folders or `PROTECTED_DIRS`, the issue gets one comment and nothing changes. Each step
   is an issue comment; the issue is resolved when the new version is in the archive, or for a movie that stays in Radarr
   when its better file is imported. A download that isn't there after 3 days makes way for another search, unless Radarr's
   queue shows that it made progress within the last 3 days; that also holds off giving up. One that arrives later still
   counts: the issue is resolved as usual, and a movie that left Radarr isn't added again. When Seerr
   doesn't answer while the issue is being resolved, the next run tries again. Without a better release it retries daily for `SEERR_UPGRADE_DAYS`, then gives up and
   restores Radarr (once Seerr has taken the comment that says so); closing the issue stops it too. A movie it added is removed from Radarr again with its import
   exclusion, tried on every run until Radarr confirms, unless another issue still works on that movie or its download arrived. While the download may still
   arrive, the movie stays; it is removed 3 days after the grab or the last progress, whichever is later.
   A download still in Radarr's queue then goes with it, from qBittorrent too; if that fails, the movie stays for the next run. A download outside
   `DELETE_ROOTS`, or one curator can't find in qBittorrent, stays and the movie still goes. When Jellyfin can't say which versions exist, nothing is grabbed.
   Then, or when Radarr doesn't answer the search or the look at its queue, the next run tries again; only a 404 from Radarr counts as
   the movie having left it.

    **Bad episodes**: a **Video** issue on a single episode asks for another copy. curator marks the download behind
    the current file as failed, so Sonarr blocklists that release (for a season pack: the whole pack) and searches
    again. Sonarr only takes upgrades, so curator also searches daily and accepts a release Sonarr turns down only
    because of the existing file, if its format score is at least as high. When Sonarr refuses the grab, the next
    release that qualifies is tried, at most 5 per search; if all are refused, curator searches again a day later. When
    Sonarr doesn't answer the grab, no other release is tried, because the download may have started: the next run
    searches again unless Sonarr's queue shows the download. When Sonarr doesn't answer the search, the next run tries
    again. The current file stays until Sonarr imports the new one; then the issue is resolved. After
    `SEERR_UPGRADE_DAYS` without another copy curator says so and stops. An issue on a whole season or show, an episode
    without a file in Sonarr, and anything in the archive get one comment and nothing changes.

    **Reopening** a closed or resolved issue starts over, with the full `SEERR_UPGRADE_DAYS`: for a movie, curator looks
    for a release better than the best version there is now; for an episode, the file that is there now counts as the bad
    one, and the releases tried before are not taken again. A movie issue closed while its download was running goes on
    with that download if Radarr's queue still shows it making progress; when Radarr doesn't answer, the next run tries
    again. An issue that stayed open after curator gave up or had
    nothing to do doesn't start again: close it, wait one `SEERR_UPGRADE_INTERVAL`, then reopen it.

    With `DRY_RUN` on, each issue is logged once a day at most, and the time doesn't count towards `SEERR_UPGRADE_DAYS`.

**The archive is never touched.** Every deletion (Sonarr episode files, files found by name, the torrent sweep,
download health) first checks the path: it must be below `DELETE_ROOTS` (default `/downloads`) and outside
`ARCHIVE_DIR`, `ANIME_ARCHIVE_DIR`, `MOVIE_ARCHIVE_DIR` and `PROTECTED_DIRS`. Anything else is refused and logged.
Archiving only copies into the archive, and per-user routing never moves anything out of it. Sonarr and Radarr delete the
old file when they import a better one, so curator never searches, grabs or marks a grab failed for a file in there
(steps 10 to 12). Upgrades the apps find on their own (RSS) don't go through curator.

## Configuration

curator doesn't start when a number, duration or yes/no setting, or an entry of `USER_FOLDERS`, `WATCHERS` or
`INTERNET_CHECK`, can't be read or is out of range: it logs the setting, the value or entry and what works, and exits. With a Docker restart
policy the container then restarts in a loop until the value is fixed. An unset or empty setting uses its default.
Accepted values:

- **Yes/no** (`DRY_RUN`, `DEBUG`): `true`/`false`, `1`/`0`, `yes`/`no` or `on`/`off`, in upper or lower case.
- **Durations**: a number with a unit, such as `90s`, `30m`, `24h` or `1h30m`. There is no unit for days: 7 days are
  `168h`. `0` needs no unit. Negative durations stop the start.
- **Numbers**: whole numbers such as `5`, not negative.
- **`USER_FOLDERS` and `WATCHERS`**: `name=value` entries separated by commas. An entry without `=`, or with nothing
  before or after it (a folder of just `/` counts as nothing), stops the start; stray commas don't.
- **`JELLYFIN_ARCHIVE_USERS`**: with a name in it, an empty `JELLYFIN_URL` or `JELLYFIN_API_KEY` stops the start:
  curator couldn't see the favourites and would delete those movies. Without it, Jellyfin stays optional.
- **`DELETE_ROOTS`**: one or more folders separated by commas. A value that names no folder, such as just `,` or a
  space, stops the start; stray commas next to a folder don't. `/` stops it too: it would allow deletions everywhere.
- **`PROTECTED_DIRS`**: absolute paths separated by commas; `/` protects everything. A value that names no folder, or
  an entry that isn't an absolute path, stops the start; stray commas next to a folder don't.
- **`INTERNET_CHECK`**: `host:port` entries separated by commas, or `0` for no check. An entry without a host or a
  port stops the start.

Numbers in brackets in the service rows are the steps above. Sonarr, Radarr, qBittorrent, Plex and Jellyfin, once
configured, also feed their `/metrics` gauges.

| Variable | Default | |
|---|---|---|
| `PORT` | `3333` | Webhook server |
| `OUTPUT_DIR` | | Marker files (one JSON per watched item); off by default, watched items are logged either way |
| `STATE_FILE` | `/data/pending.json` | Grace-period queue |
| `GRACE_PERIOD` | `24h` | Time between watching and acting; `0` acts at the next check |
| `CHECK_INTERVAL` | `5m` | How often due episodes and movies are processed; at least `1s` (`0` stops the start, it doesn't disable the check) |
| `DRY_RUN` | `false` | Log what would happen, change nothing. Watched items stay queued, each logged once per start, and are handled once it is off |
| `SONARR_URL`, `SONARR_API_KEY` | | Sonarr: rules for watched shows by tag (step 3), per-user show folders (4), download health (8), Seerr orphans (9), upgrade search and import checks for episodes (10, 11), bad episodes reported in Seerr (12) |
| `DELETE_TAG`, `ARCHIVE_TAG` | `delete-after-watch`, `archive` | Sonarr tag labels; case doesn't matter |
| `ARCHIVE_DIR` | `/archive` | Archive root |
| `ANIME_ARCHIVE_DIR` | | Archive root for Sonarr series of type anime (default: `ARCHIVE_DIR`) |
| `MOVIE_ARCHIVE_DIR`, `MOVIE_ARCHIVE_TAG` | , `archive` | Where Radarr movies tagged for the archive go (an empty folder setting disables it); the tag's case doesn't matter |
| `MOVIE_ARCHIVE_HOST_PATH` | `/volume1/Video/Movies` | The movie archive as Jellyfin sees it (version merging) |
| `MERGE_STATE_FILE` | `/data/merges.json` | Archived versions waiting for their merge in Jellyfin |
| `ARCHIVE_WAIT_STATE_FILE` | `/data/archive-waits.json` | Movies for the archive waiting for a running download, and when it last made progress |
| `JELLYFIN_URL`, `JELLYFIN_API_KEY` | | Jellyfin, needs both: the watched poll (step 1), the playing check before files are deleted, archived or upgraded (3, 7, 10; while Jellyfin doesn't answer, they wait), favourites and version merging for the movie archive (7), played marks for the upgrade search (10), the existing versions of a movie reported in Seerr (12), whether a `Video` from the webhook is an extra (1). The webhook works without them |
| `JELLYFIN_ARCHIVE_USERS` | | Jellyfin favourites of these users archive a movie like the tag. If Jellyfin has no user with one of these names, the log names it; until that is fixed, watched movies without the tag stay (and stay queued) and no favourites are archived |
| `MOVIE_DELETE_USERS` | | `USER_FOLDERS` keys whose watched movies are deleted after the grace period unless archived; empty disables. Needs `WATCHERS` |
| `RADARR_URL`, `RADARR_API_KEY` | | Radarr: deleting watched movies (step 3, with `MOVIE_DELETE_USERS`), per-user movie folders (4), the collection rule (5), the movie archive (7, with `MOVIE_ARCHIVE_DIR`), download health (8), upgrade search and import checks for movies (10, 11), better movie versions through Seerr (12) |
| `USER_FOLDERS` | | `2-alice=/base,1-mallox=/base2` (Seerr tag labels; a plain name also routes but can't be created as a tag; step 4 says how a tag is matched to a key) |
| `WATCHERS` | | `mallocator=1-mallox,owner=1-mallox,alice=2-alice`: viewing account → `USER_FOLDERS` key; only the folder's owner's viewing deletes (empty: anyone's) |
| `TV_SUBDIR`, `MOVIE_SUBDIR` | `tv`, `movies` | Subfolders below each user's base |
| `SIMKL_CLIENT_ID`, `SIMKL_TOKEN_FILE` | , `/data/simkl.json` | Simkl app and token (`access_token`, `refresh_token`, `expires_in`, `obtained_at`) |
| `SIMKL_INTERVAL` | `6h` | `0` disables the Simkl sync |
| `SIMKL_RULES_FILE` | `/data/simkl-rules.json` | Movies the collection rule already handled (includes legacy cinema decisions) |
| `SIMKL_BLOCKS_FILE` | `/data/simkl-blocks.json` | Titles the Simkl sync blocked in Seerr |
| `SEERR_URL`, `SEERR_API_KEY`, `SEERR_USER_ID` | , , `1` | Seerr, needs both the URL and the key: the Simkl sync (step 5; blocklist entries are attributed to `SEERR_USER_ID`), the reset of orphaned TV records (9), Video issues for better movie versions and bad episodes (12) |
| `PLEX_URL`, `PLEX_COLLECTION_ROOT` | , `/volume1/Video` | Plex local API (no token from an allowed network): the watched poll (step 1), the playing check before files are deleted, archived or upgraded (3, 7, 10; while Plex doesn't answer, they wait), archive folder and movie names (3, 7), the collection rule (5: movie sections below `PLEX_COLLECTION_ROOT`). The webhook works without it |
| `ARCHIVE_SHOWS`, `DELETE_SHOWS` | | Comma-separated show names for shows not in Sonarr, with the year if Sonarr has another show with that name: `One Piece (2023)` |
| `SEARCH_DIRS` | the `USER_FOLDERS` folders | Where name-based rules look for files |
| `QBT_URL`, `QBT_USER`, `QBT_PASS` | | Enables the torrent sweep and removing the running downloads of a movie that leaves Radarr (steps 3, 7); credentials optional on qBittorrent's auth whitelist |
| `QBT_CA_FILE` | | PEM certificate trusted for an `https` `QBT_URL` instead of the system roots, e.g. the WebUI's self-signed one (its names must include the URL's host). Not needed behind a certificate from a public CA |
| `SWEEP_INTERVAL` | `15m` | `0` disables the sweep |
| `SWEEP_ROOT` | `/downloads` | Only torrents saved below this path; must match qBittorrent's container path |
| `SWEEP_SKIP_CATEGORIES` | `sonarr,radarr` | Categories whose torrents their apps remove |
| `SWEEP_MAX_REMOVE` | `5` | Safety limit, see above; also the download health limit per run |
| `STALL_TIMEOUT` | `12h` | Sonarr/Radarr torrents that could download but got no data this long are rejected; `0` disables |
| `STOPPED_TIMEOUT` | `24h` | The same for Sonarr/Radarr torrents stopped before they finished; `0` disables |
| `STALL_STATE_FILE` | `/data/stalls.json` | How long each unfinished torrent has gone without data |
| `INTERNET_CHECK` | `api.simkl.com:443` with the Simkl sync on, else none | TLS (HTTPS) servers, as a `host:port` list, to tell an internet outage from stalled downloads. While none answers, nothing is rejected as stalled or stopped. Without a server (`0`, or no Simkl sync) time in such an outage counts as stalled |
| `UPGRADE_INTERVAL` | `10m` | Upgrade search and import checks; `0` disables |
| `UPGRADE_WINDOW` | `336h` | New episodes/movies are looked after for 14 days |
| `UPGRADE_LATE_INTERVAL` | `168h` | After that, unwatched files below the profile's cutoff are searched this often; `0` disables |
| `UPGRADE_FALLBACK` | `48h` | Without anything acceptable this long, the size floor (then the profile's lowest resolution, by one step) is relaxed |
| `UPGRADE_MAX_SEARCHES` | `6` | Interactive searches per run (each queries every automatic indexer) |
| `UPGRADE_STATE_FILE`, `GROUP_STATS_FILE` | `/data/upgrades.json`, `/data/groups.json` | Search schedule, measured release groups |
| `IMPORT_MIN_MB_PER_MIN` | `12` | Imports below are counted; groups staying below are passed over |
| `STATS_INTERVAL` | `2m` | Refresh of the `/metrics` gauges; `0` disables |
| `SEERR_RECONCILE_INTERVAL` | `24h` | Reset orphaned "processing" TV records in Seerr; `0` disables (needs `SEERR_URL`/`SEERR_API_KEY` and Sonarr) |
| `SEERR_UPGRADE_INTERVAL` | `15m` | Better movie versions and other copies of bad episodes through Seerr Video issues; `0` disables (needs Seerr, and Radarr for movies, Sonarr for episodes) |
| `SEERR_UPGRADE_PROFILE` | `4K preferred` | Radarr quality profile for those searches |
| `SEERR_UPGRADE_DAYS` | `14` | Give up after this many days without a better release or another copy; `0`: never |
| `SEERR_UPGRADE_STATE_FILE` | `/data/seerr-upgrades.json` | State of the handled issues |
| `WATCHED_POLL_INTERVAL` | `10m` | Poll Jellyfin/Plex watched marks; `0` disables |
| `WATCHED_LOOKBACK` | `48h` | Older marks never count |
| `WATCHED_MAX_AGE` | `4h` | A new mark older than this is treated as synced and ignored (must cover a long playback: Jellyfin dates a viewing from its start) |
| `WATCHED_BURST_MAX` | `25` | More new marks than this in one poll are held, not queued |
| `WATCHED_SEEN_FILE` | `/data/watched-seen.json` | Marks already handled |
| `ARCHIVE_IMPORT_SOCKET` | | Unix socket of a separate archive importer; when set, archive copies go through it (see below) instead of being written by this process |
| `ARCHIVE_SOURCE_DIR` | `/downloads` | Importer only: copies are accepted only from below this path |
| `DELETE_ROOTS` | `/downloads` | Deletions only below these |
| `PROTECTED_DIRS` | | More folders treated like the archive dirs: nothing is deleted in them or moved out |
| `DEBUG` | `false` | Verbose logging |

Paths must be the same inside curator, Sonarr and qBittorrent (mount the downloads share at `/downloads`
everywhere), because Sonarr and qBittorrent report their own paths.

## Separate archive importer

Set `ARCHIVE_IMPORT_SOCKET=/run/archive-import/import.sock` on the main service and run a second instance of the
same binary with `archive-importer`. Mount the archive directories read-only in the main service and read-write
only in the importer. The importer needs a read-only downloads mount (`ARCHIVE_SOURCE_DIR`, default `/downloads`),
its archive mounts (`ARCHIVE_DIR`, `ANIME_ARCHIVE_DIR`, `MOVIE_ARCHIVE_DIR`), and a private shared socket directory.
Run it without a network namespace connection, app credentials or application state. Both processes can run as
non-root users; the socket is mode 0660 and its parent must be writable only by the importer. The main service
can mount that directory read-only and connect using its shared group. Healthcheck: `curator archive-healthcheck`.

The importer accepts only regular files under downloads and destinations under its opened archive roots. It
checks the size, flushes each new file, then publishes with an atomic no-replace hard link. Existing files must
have identical content before a retry counts as successful. Symlinks cannot escape the opened roots. Only its
own randomly named staging files (`.curator-import-<26 base32 characters>`) are unlinked, after each copy and at
startup for copies cut off by a restart; it has no archive delete, replace or move API. Without
`ARCHIVE_IMPORT_SOCKET`, the main service stages its own copies the same way and removes the same stale staging
files from its archive directories at startup (with `DRY_RUN` on it only logs them). A compromised main
service can still request new copies and consume archive disk space. Isolating the importer reduces that service's
access; it does not contain a compromise of the importer itself or of the Docker host. Requests time out after
45 minutes; a failed or timed-out copy does not authorize the main service to remove the download.

## Endpoints

`curator healthcheck` (as the Docker healthcheck command) checks the running server's `/healthz` and exits 0 or 1; the image has no shell or curl.


- `POST /plex`: Plex webhook (Settings → Webhooks).
- `POST /jellyfin`: Jellyfin Webhook plugin, notification type "Playback Stop".
- `POST /`: either, detected by content type.
- `POST /sonarr`, `POST /radarr`: Sonarr/Radarr Connect webhooks; trigger per-user routing.
- `GET /pending`: the queue. `GET /healthz`: liveness.
- `GET /metrics`: Prometheus metrics. Counters since start: `curator_watched_total{source}`,
  `curator_actions_total{action}` (episode_deleted, episode_archived, file_deleted, file_archived, movie_archived,
  movie_deleted, kept_not_owner, cleanup_gave_up, torrent_swept, download_rejected with `reason` stalled/unusable, download_rescanned
  with `reason` moved, upgrade_grabbed with `reason` new/upgrade/fallback, import_mislabeled, routed, tagged,
  seerr_reset, seerr_upgrade_grabbed, seerr_upgrade_done, seerr_upgrade_gave_up,
  seerr_episode_reported, seerr_episode_grabbed, seerr_episode_replaced, seerr_episode_gave_up),
  `curator_freed_bytes_total`, `curator_upgrade_searches_total{app}`, `curator_watched_poll_held_total`, `curator_watched_poll_stale_total`.
  Gauges refreshed every `STATS_INTERVAL` from the services curator already uses: `curator_pending_items`,
  `curator_qbittorrent_torrents{state}`, `curator_qbittorrent_speed_bytes{direction}`,
  `curator_arr_queue_items{app,state}`, `curator_arr_missing{app}`, `curator_arr_library_bytes{app}`,
  `curator_arr_library_files{app}`, `curator_streams{server,kind}` (Plex/Jellyfin sessions: direct, transcode_hw,
  transcode_sw) and `curator_stats_last_success_timestamp_seconds{source}`. Gauges set by the upgrade search and
  import checks: `curator_upgrade_candidates{state}` (tracked, due), `curator_recent_import_mb_per_minute{app,item,group}`,
  `curator_recent_imports_below_floor{app}`, `curator_group_mb_per_minute{group}`.

## Development

```bash
golangci-lint run      # lint and format check (.golangci.yml); `golangci-lint fmt` fixes formatting
go test -race ./...
docker build -t curator .
```

CI runs the same lint and race tests on every Go change. Releases: pushing a `vX.Y.Z` tag builds binaries for
Linux, macOS and Windows (amd64, arm64) with the tag as the version, a GitHub release with checksums, and the
multi-platform image `mallox/curator` on Docker Hub (tag and `latest`). The binary logs its version at start.

## License

Apache License 2.0, see [LICENSE](LICENSE).
