package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"
)

// readState fills v from the JSON state file at path. A missing file or an empty path leaves v as it is; a file that
// can't be read is logged under name.
func readState(name, path string, v any) {
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("%s: reading %s: %v", name, path, err)
	}
}

// writeState saves v at path (replaceFile); an empty path keeps it in memory only.
func writeState(name, path string, v any) {
	if path == "" {
		return
	}
	data, err := json.MarshalIndent(v, "", " ")
	if err == nil {
		err = replaceFile(path, data, 0o644)
	}
	if err != nil {
		log.Printf("%s: saving %s: %v", name, path, err)
	}
}

// replaceFile writes data to a temp file beside path and renames it over path, so a failed write leaves the old file as it was.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
