package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

const recordVersion = 1

// RecordUnit is one unit file owned by instllr sync.
type RecordUnit struct {
	Name        string   `json:"name"`
	Credentials []string `json:"credentials,omitempty"`
}

// Record is the authoritative description of an app's installed generation. It
// holds names and identities, never secret values or anything derived from them.
type Record struct {
	Version    int          `json:"version"`
	App        string       `json:"app"`
	Service    string       `json:"service"`
	Host       string       `json:"host,omitempty"`
	Source     string       `json:"source"`
	Tag        string       `json:"tag"`
	Asset      AssetInfo    `json:"asset"`
	Manifest   *Conf        `json:"manifest"`
	Commit     string       `json:"commit"`
	ReleaseDir string       `json:"release_dir"`
	Units      []RecordUnit `json:"units"`
	Orphans    []string     `json:"orphans,omitempty"` // files left behind by a rename
}

func (r *Record) unit(name string) *RecordUnit {
	for i := range r.Units {
		if r.Units[i].Name == name {
			return &r.Units[i]
		}
	}
	return nil
}

func (s *System) recordPath(app string) string { return s.Paths.state("apps", app+".json") }

// loadRecords reads all app records. A damaged record is an error: guessing
// could make sync overwrite or abandon running services.
func (s *System) loadRecords() (map[string]*Record, error) {
	entries, err := os.ReadDir(s.Paths.state("apps"))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]*Record{}, nil
	}
	if err != nil {
		return nil, err
	}
	records := map[string]*Record{}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := s.recordPath(id)
		data, err := s.readTrusted(path, true, 4<<20)
		if err != nil {
			return nil, fmt.Errorf("state record: %w", err)
		}
		var r Record
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil || r.Version != recordVersion || r.App != id || r.Service == "" || r.Tag == "" ||
			r.ReleaseDir == "" || len(r.Units) == 0 {
			return nil, fmt.Errorf("state record %s is damaged or from another version; restore it, or move it away and use sync --adopt %s", path, id)
		}
		records[id] = &r
	}
	return records, nil
}

// unitDirective returns the single value of a directive in a unit file.
func unitDirective(unit []byte, key string) string {
	value := ""
	for _, line := range strings.Split(string(unit), "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			if value != "" {
				return ""
			}
			value = v
		}
	}
	return value
}
