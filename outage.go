package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// errOutage marks a failed request to an app that isn't answering: no connection, a timeout, an answer that breaks
// off, or a 5xx; also any failed lookup of a show's folder in Plex (archiveShowDir) or of torrents in qBittorrent
// (removeMovieDownloads). It says nothing about the queued item, so ProcessDue keeps the item without counting an
// attempt.
var errOutage = errors.New("not answering")

func outage(err error) error { return fmt.Errorf("%w: %w", errOutage, err) }

// isOutageStatus reports whether a status means the app is down. A 500 to a DELETE is about that one item: Sonarr and
// Radarr send it when they can't remove the file.
func isOutageStatus(method string, code int) bool {
	return code >= 500 && (method != http.MethodDelete || code != http.StatusInternalServerError)
}

// decodeAnswer reads a JSON answer into out. An answer that breaks off is an outage, one that isn't the expected JSON
// is not.
func decodeAnswer(body io.Reader, out any) error {
	err := json.NewDecoder(body).Decode(out)
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	if err == nil || errors.As(err, &syntax) || errors.As(err, &mismatch) {
		return err
	}
	return outage(err)
}
