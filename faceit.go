package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
)

// Match is the part of a FACEIT match the namer needs.
type Match struct {
	Started int64    `json:"started"`
	Team1   string   `json:"team1,omitempty"`
	Team2   string   `json:"team2,omitempty"`
	Maps    []string `json:"maps,omitempty"`
	Scores  []string `json:"scores,omitempty"`
}

var (
	errKey     = errors.New("FACEIT rejected the API key")
	errNoMatch = errors.New("FACEIT doesn't know this match")
)

// Faceit talks to the official FACEIT Data API. Finished matches never change,
// so answers are kept on disk and each match is asked for once.
type Faceit struct {
	Base  string
	cache string
	http  *http.Client

	mu    sync.Mutex
	key   string
	known map[string]Match
}

func NewFaceit(cacheFile string) *Faceit {
	f := &Faceit{Base: "https://open.faceit.com/data/v4", cache: cacheFile,
		http: &http.Client{Timeout: 15 * time.Second}, known: map[string]Match{}}
	if b, err := os.ReadFile(cacheFile); err == nil {
		_ = json.Unmarshal(b, &f.known)
	}
	if f.known == nil {
		f.known = map[string]Match{}
	}
	return f
}

func (f *Faceit) SetKey(k string) { f.mu.Lock(); f.key = k; f.mu.Unlock() }

func (f *Faceit) get(ctx context.Context, key, path string, into any) error {
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, "GET", f.Base+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept", "application/json")
		res, err := f.http.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) { // leave the long address out of the message
				err = ue.Err
			}
			return fmt.Errorf("can't reach FACEIT: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if err != nil {
			return fmt.Errorf("can't reach FACEIT: %w", err)
		}
		switch {
		case res.StatusCode == 200:
			return json.Unmarshal(body, into)
		case res.StatusCode == 401 || res.StatusCode == 403:
			return errKey
		case res.StatusCode == 404:
			return errNoMatch
		case (res.StatusCode == 429 || res.StatusCode >= 500) && try < 3:
			wait := time.Duration(1<<try) * time.Second
			if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s >= 0 && s <= 30 {
				wait = time.Duration(s) * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		default:
			return fmt.Errorf("FACEIT answered with error %d", res.StatusCode)
		}
	}
}

// CheckKey makes one small request to see whether a key works.
func (f *Faceit) CheckKey(ctx context.Context, key string) error {
	var any json.RawMessage
	return f.get(ctx, key, "/games?offset=0&limit=1", &any)
}

// Cached returns a match that was looked up before.
func (f *Faceit) Cached(id string) (Match, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.known[id]
	return m, ok
}

// Lookup asks FACEIT when a match was played and who played it.
func (f *Faceit) Lookup(ctx context.Context, id string) (Match, error) {
	if m, ok := f.Cached(id); ok {
		return m, nil
	}
	f.mu.Lock()
	key := f.key
	f.mu.Unlock()
	if key == "" {
		return Match{}, errKey
	}
	var r struct {
		StartedAt  int64 `json:"started_at"`
		FinishedAt int64 `json:"finished_at"`
		Teams      map[string]struct {
			Name string `json:"name"`
		} `json:"teams"`
	}
	if err := f.get(ctx, key, "/matches/"+url.PathEscape(id), &r); err != nil {
		return Match{}, err
	}
	m := Match{Started: r.StartedAt, Team1: r.Teams["faction1"].Name, Team2: r.Teams["faction2"].Name}
	if m.Started == 0 {
		m.Started = r.FinishedAt
	}
	if m.Started > 1e11 { // milliseconds
		m.Started /= 1000
	}
	if m.Started <= 0 {
		return Match{}, errors.New("FACEIT has no start time for this match")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.known[id] = m
	return m, nil
}

// Save writes the lookup cache.
func (f *Faceit) Save() {
	f.mu.Lock()
	b, _ := json.Marshal(f.known)
	f.mu.Unlock()
	_ = writeFile(f.cache, b)
}
