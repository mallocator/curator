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

// writeState saves v at path atomically (temp file and rename); an empty path keeps it in memory only.
func writeState(name, path string, v any) {
	if path == "" {
		return
	}
	data, err := json.MarshalIndent(v, "", " ")
	if err == nil {
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o644); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		log.Printf("%s: saving %s: %v", name, path, err)
	}
}
