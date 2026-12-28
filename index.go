package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	indexFile = "demo-index.json"
	csvFile   = "demos.csv"
)

// Row describes one demo in the output folder.
type Row struct {
	File      string    `json:"file"` // relative to the output folder
	Key       string    `json:"key"`  // identifies the match, see sourceKey
	Map       string    `json:"map"`
	When      time.Time `json:"when"`
	DateFrom  string    `json:"date_from"`
	Minutes   float64   `json:"minutes"`
	MatchID   string    `json:"match_id"`
	Game      string    `json:"game"`
	Team1     string    `json:"team1"`
	Team2     string    `json:"team2"`
	Server    string    `json:"server"`
	Bytes     int64     `json:"bytes"`
	Original  string    `json:"original"`
	Extracted time.Time `json:"extracted"`
}

// Index is the list of demos in one output folder. It is what stops a second run
// from unpacking the same match again.
type Index struct {
	dir  string
	Rows []*Row `json:"demos"`
}

func LoadIndex(dir string) (*Index, error) {
	ix := &Index{dir: dir}
	b, err := os.ReadFile(filepath.Join(dir, indexFile))
	if os.IsNotExist(err) {
		return ix, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, ix); err != nil {
		return nil, fmt.Errorf("%s in the output folder is damaged. Rename or delete it, then scan again: %w", indexFile, err)
	}
	return ix, nil
}

func (ix *Index) path(r *Row) string { return filepath.Join(ix.dir, filepath.FromSlash(r.File)) }

func (ix *Index) exists(r *Row) bool {
	fi, err := os.Stat(ix.path(r))
	return err == nil && fi.Size() == r.Bytes
}

// ByKey returns the row for a match if its demo is still in the folder.
func (ix *Index) ByKey(key string) *Row {
	for _, r := range ix.Rows {
		if r.Key == key && ix.exists(r) {
			return r
		}
	}
	return nil
}

func (ix *Index) ByFile(rel string) *Row {
	for _, r := range ix.Rows {
		if strings.EqualFold(r.File, filepath.ToSlash(rel)) && ix.exists(r) {
			return r
		}
	}
	return nil
}

func (ix *Index) Put(n *Row) {
	for i, r := range ix.Rows {
		if r.Key == n.Key {
			ix.Rows[i] = n
			return
		}
	}
	ix.Rows = append(ix.Rows, n)
}

// Save writes the index, and the same list as a CSV for Excel or pandas. A CSV
// that Excel holds open can't be replaced, which is reported but harmless.
func (ix *Index) Save() error {
	b, err := json.MarshalIndent(ix, "", " ")
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(ix.dir, indexFile), b); err != nil {
		return err
	}
	rows := make([]*Row, len(ix.Rows))
	copy(rows, ix.Rows)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].When.Before(rows[j].When) })
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"file", "map", "date", "time", "date_source", "minutes", "team1", "team2", "match_id", "map_number", "server", "size_mb", "original_name"})
	for _, r := range rows {
		clock := ""
		if r.DateFrom == dateFromFaceit {
			clock = r.When.Local().Format("15:04")
		}
		_ = w.Write([]string{r.File, r.Map, r.When.Local().Format("2006-01-02"), clock, r.DateFrom,
			fmt.Sprintf("%.0f", r.Minutes), safeCell(r.Team1), safeCell(r.Team2), r.MatchID, r.Game,
			safeCell(r.Server), fmt.Sprintf("%.1f", float64(r.Bytes)/1e6), safeCell(r.Original)})
	}
	w.Flush()
	if err := writeFile(filepath.Join(ix.dir, csvFile), buf.Bytes()); err != nil {
		return errCSVBusy
	}
	return nil
}

var errCSVBusy = fmt.Errorf("%s is open in another program, so it wasn't updated. Close it and it will catch up on the next run", csvFile)

// safeCell stops a team name like "=cmd()" from running as a spreadsheet formula.
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// writeFile replaces a file in one step, so a crash can't leave half of it.
func writeFile(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
