package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	lookupDays  = 30 // demos are usually gone from FACEIT after about a month
	maxMatches  = 300
	roomsAtOnce = 10
)

// Played is one match in a player's history.
type Played struct {
	ID     string   `json:"id"`
	Start  int64    `json:"start"`
	Date   string   `json:"date"`
	Team1  string   `json:"team1"`
	Team2  string   `json:"team2"`
	Event  string   `json:"event"`
	Maps   []string `json:"maps"`   // more than one in a series, empty if unknown
	Scores []string `json:"scores"` // one per map, the player first in a single-map match
	Result string   `json:"result"` // "Won", "Lost" or ""
	Have   int      `json:"have"`   // demos of this match in the output folder
	Listed bool     `json:"listed"` // downloaded, waiting to be extracted
	Opened bool     `json:"opened"`
}

// Player is the result of a lookup: a player, or a whole team.
type Player struct {
	Name    string   `json:"name"`
	Team    bool     `json:"team"`
	Roster  []string `json:"roster"` // current members of a team
	Matches []Played `json:"matches"`
}

var profileRe = regexp.MustCompile(`(?i)faceit\.com/(?:[a-z-]+/)?players(?:-modal)?/([^/?#\s]+)`)

// cleanNick accepts a username or a pasted profile link.
func cleanNick(s string) string {
	s = strings.TrimSpace(s)
	if m := profileRe.FindStringSubmatch(s); m != nil {
		if n, err := url.PathUnescape(m[1]); err == nil {
			return n
		}
		return m[1]
	}
	return s
}

type playerRef struct {
	ID   string `json:"player_id"`
	Nick string `json:"nickname"`
}

// histItem is one match in the history that FACEIT returns.
type histItem struct {
	ID       string `json:"match_id"`
	Event    string `json:"competition_name"`
	Started  int64  `json:"started_at"`
	Finished int64  `json:"finished_at"`
	Results  struct {
		Winner string `json:"winner"`
	} `json:"results"`
	Teams map[string]histTeam `json:"teams"`
}

type histTeam struct {
	ID      string      `json:"team_id"`
	Name    string      `json:"nickname"`
	Players []playerRef `json:"players"`
}

func (f *Faceit) theKey() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.key == "" {
		return "", errors.New("add a FACEIT key first")
	}
	return f.key, nil
}

// findPlayer looks for the exact username first, then ignores upper and lower case.
func (f *Faceit) findPlayer(ctx context.Context, key, nick string) (playerRef, error) {
	var p playerRef
	if uuidRe.MatchString(nick) {
		if err := f.get(ctx, key, "/players/"+strings.ToLower(nick), &p); err == nil && p.ID != "" {
			return p, nil
		}
		return playerRef{}, errors.New("no player has this ID. If it belongs to a team, switch to Team")
	}
	err := f.get(ctx, key, "/players?game=cs2&nickname="+url.QueryEscape(nick), &p)
	if err == nil && p.ID != "" {
		return p, nil
	}
	if err != nil && !errors.Is(err, errNoMatch) {
		return p, err
	}
	var found struct {
		Items []playerRef `json:"items"`
	}
	if err := f.get(ctx, key, "/search/players?game=cs2&limit=20&nickname="+url.QueryEscape(nick), &found); err != nil && !errors.Is(err, errNoMatch) {
		return p, err
	}
	var close []string
	for _, x := range found.Items {
		if strings.EqualFold(x.Nick, nick) {
			return x, nil
		}
		if len(close) < 4 {
			close = append(close, x.Nick)
		}
	}
	if len(close) > 0 {
		return p, fmt.Errorf("no CS2 player is called %q. Similar names: %s", nick, strings.Join(close, ", "))
	}
	return p, fmt.Errorf("no CS2 player is called %q", nick)
}

// played returns everything a player played since the given time.
func (f *Faceit) played(ctx context.Context, key, player string, since time.Time) ([]histItem, error) {
	var out []histItem
	for off := 0; off < maxMatches; off += 100 {
		var h struct {
			Items []histItem `json:"items"`
		}
		err := f.get(ctx, key, fmt.Sprintf("/players/%s/history?game=cs2&from=%d&offset=%d&limit=100", url.PathEscape(player), since.Unix(), off), &h)
		if errors.Is(err, errNoMatch) {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, h.Items...)
		if len(h.Items) < 100 {
			break
		}
	}
	return out, nil
}

// History returns a player's finished matches since the given time, newest first.
func (f *Faceit) History(ctx context.Context, nick string, since time.Time) (Player, error) {
	key, err := f.theKey()
	if err != nil {
		return Player{}, err
	}
	who, err := f.findPlayer(ctx, key, nick)
	if err != nil {
		return Player{}, err
	}
	items, err := f.played(ctx, key, who.ID, since)
	if err != nil {
		return Player{}, err
	}
	out := Player{Name: who.Nick}
	f.collect(ctx, key, &out, items, []string{who.ID}, since, func(t histTeam) bool {
		return slices.ContainsFunc(t.Players, func(p playerRef) bool { return p.ID == who.ID })
	})
	return out, nil
}

// collect turns history items into the list for the window. ours picks the side
// that was looked up. wanted names the players whose statistics hold the maps.
func (f *Faceit) collect(ctx context.Context, key string, out *Player, items []histItem, wanted []string, since time.Time, ours func(histTeam) bool) {
	out.Matches = []Played{}
	at := map[string]int{}
	for _, m := range items {
		ref := parseFaceit(m.ID)
		if _, dup := at[ref.ID]; dup || ref.ID == "" {
			continue
		}
		if m.Started == 0 {
			m.Started = m.Finished
		}
		p := Played{ID: ref.ID, Start: m.Started, Event: m.Event, Team1: m.Teams["faction1"].Name, Team2: m.Teams["faction2"].Name,
			Date: time.Unix(m.Started, 0).Format("2006-01-02 15:04"), Maps: []string{}, Scores: []string{}}
		for side, t := range m.Teams {
			if ours(t) && m.Results.Winner != "" {
				p.Result = "Lost"
				if side == m.Results.Winner {
					p.Result = "Won"
				}
			}
		}
		at[ref.ID] = len(out.Matches)
		out.Matches = append(out.Matches, p)
	}
	if len(out.Matches) == 0 {
		return
	}
	f.addMaps(ctx, key, wanted, since, out, at)
	sort.SliceStable(out.Matches, func(i, j int) bool { return out.Matches[i].Start > out.Matches[j].Start })

	// The namer can use these answers, which saves one request per demo later.
	f.mu.Lock()
	for _, p := range out.Matches {
		if p.Start > 0 {
			f.known[p.ID] = Match{Started: p.Start, Team1: p.Team1, Team2: p.Team2, Maps: p.Maps, Scores: p.Scores}
		}
	}
	f.mu.Unlock()
	f.Save()
}

type mapPlayed struct {
	round       int
	name, score string
}

func statOf(m map[string]any, k string) string {
	if v, ok := m[k]; ok && v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

// mapsOf adds the maps from one player's statistics, for matches that have none yet.
func (f *Faceit) mapsOf(ctx context.Context, key, player string, since time.Time, at map[string]int, got map[string][]mapPlayed) {
	had := map[string]bool{}
	for id := range got {
		had[id] = true
	}
	for off := 0; off <= 200; off += 100 {
		var s struct {
			Items []struct {
				Stats map[string]any `json:"stats"`
			} `json:"items"`
		}
		if f.get(ctx, key, fmt.Sprintf("/players/%s/games/cs2/stats?from=%d&offset=%d&limit=100", url.PathEscape(player), since.UnixMilli(), off), &s) != nil {
			break
		}
		for _, it := range s.Items {
			id := parseFaceit(statOf(it.Stats, "Match Id")).ID
			_, wanted := at[id]
			if m := statOf(it.Stats, "Map"); wanted && !had[id] && m != "" {
				n, _ := strconv.Atoi(statOf(it.Stats, "Match Round"))
				got[id] = append(got[id], mapPlayed{n, m, statOf(it.Stats, "Score")})
			}
		}
		if len(s.Items) < 100 {
			break
		}
	}
}

// addMaps fills in maps and scores. A player's stats hold up to 100 matches per
// request; matches missing there are asked for one by one. Maps are a nicety, so
// a failure here leaves them blank instead of failing the lookup.
func (f *Faceit) addMaps(ctx context.Context, key string, players []string, since time.Time, out *Player, at map[string]int) {
	got := map[string][]mapPlayed{}
	for _, id := range players {
		// One player is usually enough, a team needs the others for matches they sat out.
		if f.mapsOf(ctx, key, id, since, at, got); len(got) >= len(at) {
			break
		}
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	var missing []string // settled before the goroutines below start writing to got
	for id := range at {
		if len(got[id]) == 0 {
			missing = append(missing, id)
		}
	}
	for _, id := range missing {
		if c, ok := f.Cached(id); ok && len(c.Maps) > 0 {
			p := &out.Matches[at[id]]
			p.Maps, p.Scores = c.Maps, c.Scores
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			var s struct {
				Rounds []struct {
					Round string         `json:"match_round"`
					Stats map[string]any `json:"round_stats"`
				} `json:"rounds"`
			}
			if err := f.get(ctx, key, "/matches/"+url.PathEscape(id)+"/stats", &s); err != nil {
				if !errors.Is(err, errNoMatch) {
					stop()
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, r := range s.Rounds {
				if m := statOf(r.Stats, "Map"); m != "" {
					n, _ := strconv.Atoi(r.Round)
					got[id] = append(got[id], mapPlayed{n, m, statOf(r.Stats, "Score")})
				}
			}
		}()
	}
	wg.Wait()
	for id, l := range got {
		i, ok := at[id]
		if !ok {
			continue
		}
		sort.SliceStable(l, func(a, b int) bool { return l[a].round < l[b].round })
		p := &out.Matches[i]
		for _, m := range l {
			p.Maps = append(p.Maps, shortMap(m.name))
			p.Scores = append(p.Scores, tidyScore(m.score, p.Result, len(l) == 1))
		}
	}
}

// tidyScore turns "9 / 13" into "13-9" for a win. FACEIT doesn't say whose score
// comes first, but in a single-map match the winner has the higher one.
func tidyScore(s, result string, single bool) string {
	a, b, ok := strings.Cut(strings.ReplaceAll(s, " ", ""), "/")
	x, e1 := strconv.Atoi(a)
	y, e2 := strconv.Atoi(b)
	if !ok || e1 != nil || e2 != nil {
		return ""
	}
	if !single || result == "" || (result == "Won") == (x < y) {
		x, y = max(x, y), min(x, y)
		if single && result == "Lost" {
			x, y = y, x
		}
	}
	return fmt.Sprintf("%d-%d", x, y)
}

// Find looks up a player or a team and shows the matches in the window. When a
// team name fits several teams, it returns them instead, for the person to pick.
func (e *Engine) Find(ctx context.Context, text string, team bool) ([]TeamChoice, error) {
	text = strings.TrimSpace(text)
	// A pasted link says by itself what it is.
	if m := teamLinkRe.FindStringSubmatch(text); m != nil {
		text, team = m[1], true
	} else if n := cleanNick(text); n != text {
		text, team = n, false
	}
	if text == "" {
		if team {
			return nil, errors.New("type a team name or ID")
		}
		return nil, errors.New("type a FACEIT username")
	}
	since := time.Now().AddDate(0, 0, -lookupDays)
	var p Player
	var err error
	if team {
		var choices []TeamChoice
		if p, choices, err = e.faceit.TeamHistory(ctx, text, since); len(choices) > 0 {
			return choices, nil
		}
	} else {
		p, err = e.faceit.History(ctx, text, since)
	}
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.player = &p
	e.set.Player, e.set.PlayerTeam = p.Name, p.Team
	_ = e.saveConfig()
	e.mu.Unlock()
	e.markOwned()
	e.push()
	return nil, nil
}

// markOwned notes which looked-up matches are already on this PC, and which
// downloads are no longer needed.
func (e *Engine) markOwned() {
	e.mu.Lock()
	out := e.set.Out
	e.mu.Unlock()
	have := map[string]int{}
	var left []leftover
	e.outMu.Lock()
	if ix, err := LoadIndex(out); err == nil {
		left = e.findLeftovers(ix)
		for _, r := range ix.Rows {
			if r.MatchID != "" && ix.exists(r) {
				have[r.MatchID]++
			}
		}
	}
	e.outMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.leftover = left
	if e.player == nil {
		return
	}
	listed := map[string]bool{}
	for _, it := range e.items {
		if it.Status == stReady && it.Action != actRename {
			listed[it.ref.ID] = true
		}
	}
	for i := range e.player.Matches {
		m := &e.player.Matches[i]
		m.Have, m.Listed = have[m.ID], listed[m.ID]
	}
}

// OpenRooms opens match rooms in the browser, a few at a time, and starts
// watching so that the demos are extracted as they arrive.
func (e *Engine) OpenRooms(ids []string) (int, error) {
	e.mu.Lock()
	if e.player == nil {
		e.mu.Unlock()
		return 0, errors.New("look up a player first")
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var urls []string
	for i := range e.player.Matches {
		// Only IDs from the lookup, which are known to be a number and a UUID.
		if m := &e.player.Matches[i]; want[m.ID] && len(urls) < roomsAtOnce {
			urls = append(urls, "https://www.faceit.com/en/cs2/room/"+m.ID)
			m.Opened = true
		}
	}
	e.mu.Unlock()
	if len(urls) == 0 {
		return 0, errors.New("pick at least one match")
	}
	e.watchNow()
	for i, u := range urls {
		if i > 0 {
			time.Sleep(250 * time.Millisecond) // lets the browser keep them in order
		}
		if err := e.open(u); err != nil {
			return i, fmt.Errorf("can't open the browser: %w", err)
		}
	}
	e.push()
	return len(urls), nil
}
