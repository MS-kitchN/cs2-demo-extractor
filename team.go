package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// FACEIT has no list of a team's matches. So the histories of all current members
// are put together, and only matches they played as this team are kept.

var (
	uuidRe     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	teamLinkRe = regexp.MustCompile(`(?i)faceit\.com/(?:[a-z-]+/)?teams?/([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`)
)

const (
	maxChoices = 8
	fullTeam   = 5
)

// TeamChoice is one of several teams that a name may mean.
type TeamChoice struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Roster []string `json:"roster"`
}

type teamInfo struct {
	ID      string `json:"team_id"`
	Name    string `json:"name"`
	Members []struct {
		ID   string `json:"user_id"`
		Nick string `json:"nickname"`
	} `json:"members"`
}

func (t teamInfo) nicks() []string {
	out := []string{}
	for _, m := range t.Members {
		out = append(out, m.Nick)
	}
	return out
}

func (f *Faceit) team(ctx context.Context, key, id string) (teamInfo, error) {
	var t teamInfo
	err := f.get(ctx, key, "/teams/"+url.PathEscape(strings.ToLower(id)), &t)
	if errors.Is(err, errNoMatch) || err == nil && t.ID == "" {
		return t, errors.New("no team has this ID. If it belongs to a player, switch to Player")
	}
	return t, err
}

// findTeam returns the one team that is meant, or the teams it could be.
func (f *Faceit) findTeam(ctx context.Context, key, text string) (teamInfo, []TeamChoice, error) {
	if uuidRe.MatchString(text) {
		t, err := f.team(ctx, key, text)
		return t, nil, err
	}
	var found struct {
		Items []teamInfo `json:"items"`
	}
	if err := f.get(ctx, key, "/search/teams?game=cs2&limit=50&nickname="+url.QueryEscape(text), &found); err != nil && !errors.Is(err, errNoMatch) {
		return teamInfo{}, nil, err
	}
	// Team names aren't unique. Exact ones come first, and hide the others.
	same := slices.DeleteFunc(slices.Clone(found.Items), func(t teamInfo) bool { return !strings.EqualFold(strings.TrimSpace(t.Name), text) })
	list := found.Items
	if len(same) > 0 {
		list = same
	}
	if len(list) == 0 {
		return teamInfo{}, nil, fmt.Errorf("no CS2 team is called %q. A link to the team's page or its ID works too", text)
	}
	more := len(list) > maxChoices
	list = list[:min(len(list), maxChoices)]

	full := make([]teamInfo, len(list))
	var wg sync.WaitGroup
	for i, t := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if x, err := f.team(ctx, key, t.ID); err == nil {
				full[i] = x
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return teamInfo{}, nil, err
	}
	full = slices.DeleteFunc(full, func(t teamInfo) bool { return len(t.Members) == 0 }) // disbanded
	if len(full) == 0 {
		return teamInfo{}, nil, fmt.Errorf("teams called %q have no members any more", text)
	}
	if len(full) == 1 && len(same) > 0 && !more {
		return full[0], nil, nil
	}
	slices.SortStableFunc(full, func(a, b teamInfo) int {
		return cmp.Compare(min(len(b.Members), fullTeam), min(len(a.Members), fullTeam))
	})
	out := []TeamChoice{}
	for _, t := range full {
		out = append(out, TeamChoice{t.ID, t.Name, t.nicks()})
	}
	return teamInfo{}, out, nil
}

// playedAs tells whether one side of a match was this team: entered under its ID
// or name, or a queue match with five of its members together.
func (t teamInfo) playedAs(side histTeam) bool {
	if side.ID != "" && strings.EqualFold(side.ID, t.ID) {
		return true
	}
	n := 0
	for _, p := range side.Players {
		for _, m := range t.Members {
			if p.ID == m.ID {
				n++
				break
			}
		}
	}
	return n >= fullTeam || n > 0 && t.Name != "" && strings.EqualFold(strings.TrimSpace(side.Name), strings.TrimSpace(t.Name))
}

// TeamHistory returns the matches of a team since the given time.
func (f *Faceit) TeamHistory(ctx context.Context, text string, since time.Time) (Player, []TeamChoice, error) {
	key, err := f.theKey()
	if err != nil {
		return Player{}, nil, err
	}
	t, choices, err := f.findTeam(ctx, key, text)
	if err != nil || len(choices) > 0 {
		return Player{}, choices, err
	}
	if len(t.Members) == 0 {
		return Player{}, nil, fmt.Errorf("%s has no members any more", t.Name)
	}

	each := make([][]histItem, len(t.Members))
	errs := make([]error, len(t.Members))
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, m := range t.Members {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			each[i], errs[i] = f.played(ctx, key, m.ID, since)
		}()
	}
	wg.Wait()
	// Half a list would look complete, so one failed member fails the lookup.
	for _, err := range errs {
		if err != nil {
			return Player{}, nil, err
		}
	}
	var items []histItem
	var ids []string
	count := map[string]int{} // matches per member, the most active one is asked for maps first
	for i, l := range each {
		for _, m := range l {
			for _, side := range m.Teams {
				if t.playedAs(side) {
					items = append(items, m)
					count[t.Members[i].ID]++
					break
				}
			}
		}
		ids = append(ids, t.Members[i].ID)
	}
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(count[b], count[a]) })
	out := Player{Name: t.Name, Team: true, Roster: t.nicks()}
	f.collect(ctx, key, &out, items, ids, since, t.playedAs)
	return out, nil, nil
}
