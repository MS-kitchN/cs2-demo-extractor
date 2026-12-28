package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type obj = map[string]any

const (
	owls  = "aaaaaaaa-1111-4222-8333-444444444444"
	owls2 = "bbbbbbbb-1111-4222-8333-444444444444"
	old   = "cccccccc-1111-4222-8333-444444444444"
	solo  = "dddddddd-1111-4222-8333-444444444444"
)

// fakeTeams knows the team Night Owls (players o1 to o6), a second one with the
// same name, a disbanded one, and one with a name of its own.
func fakeTeams(t *testing.T, e *Engine) *int {
	member := func(ids ...string) []obj {
		var l []obj
		for _, x := range ids {
			l = append(l, obj{"user_id": x, "nickname": "nick_" + x})
		}
		return l
	}
	teams := map[string]obj{
		owls:  {"team_id": owls, "name": "Night Owls", "members": member("o1", "o2", "o3", "o4", "o5", "o6")},
		owls2: {"team_id": owls2, "name": "night owls", "members": member("z1")},
		old:   {"team_id": old, "name": "Night Owls", "members": []obj{}},
		solo:  {"team_id": solo, "name": "River Six", "members": member("r1", "r2")},
	}
	now := time.Now().Unix()
	match := func(n int, team, name string, players ...string) obj {
		var l []obj
		for _, p := range players {
			l = append(l, obj{"player_id": p})
		}
		return obj{"match_id": id(n), "started_at": now - int64(n)*3600, "competition_name": "ESEA", "results": obj{"winner": "faction2"},
			"teams": obj{"faction1": obj{"team_id": "x", "nickname": "Other", "players": []obj{{"player_id": "q"}}}, "faction2": obj{"team_id": team, "nickname": name, "players": l}}}
	}
	official := match(1, owls, "Night Owls", "o1", "o2", "o3", "o4", "o5")
	benched := match(2, owls, "Night Owls", "o2", "o3", "o4", "o5", "o6") // o1 sat out
	stack := match(3, "queue", "team_o1", "o1", "o2", "o3", "o4", "o5")
	pug := match(4, "queue", "team_o1", "o1", "o2", "q1", "q2", "q3")
	renamed := match(5, "other-id", "NIGHT OWLS", "o1", "o9", "o8", "o7", "o0") // league entry with its own ID
	history := map[string][]obj{"o1": {official, stack, pug, renamed}, "o2": {official, benched, stack, pug}, "o6": {benched}}
	stat := func(n int, m string) obj { return obj{"stats": obj{"Match Id": id(n), "Map": m, "Score": "7 / 13"}} }
	stats := map[string][]obj{"o1": {stat(1, "de_nuke"), stat(3, "de_mirage"), stat(4, "de_train"), stat(5, "de_dust2")}, "o2": {stat(1, "de_nuke"), stat(2, "de_ancient"), stat(3, "de_mirage")}}

	broken := 0 // 1: a member's history fails
	mux := http.NewServeMux()
	send := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("/teams/{id}", func(w http.ResponseWriter, r *http.Request) {
		if x, ok := teams[r.PathValue("id")]; ok {
			send(w, x)
			return
		}
		w.WriteHeader(404)
	})
	mux.HandleFunc("/search/teams", func(w http.ResponseWriter, r *http.Request) {
		l := []obj{}
		for _, i := range []string{old, owls2, owls, solo} {
			if strings.Contains(strings.ToLower(teams[i]["name"].(string)), strings.ToLower(r.URL.Query().Get("nickname"))) {
				l = append(l, obj{"team_id": i, "name": teams[i]["name"]})
			}
		}
		send(w, obj{"items": l})
	})
	mux.HandleFunc("/players/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		if broken == 1 && r.PathValue("id") == "o4" {
			w.WriteHeader(400)
			return
		}
		send(w, obj{"items": history[r.PathValue("id")]})
	})
	mux.HandleFunc("/players/{id}/games/cs2/stats", func(w http.ResponseWriter, r *http.Request) { send(w, obj{"items": stats[r.PathValue("id")]}) })
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	e.faceit.Base, e.key = s.URL, "good"
	e.faceit.SetKey("good")
	return &broken
}

func TestFindTeam(t *testing.T) {
	r := newRig(t)
	broken := fakeTeams(t, r.Engine)
	ctx := context.Background()
	for _, in := range []string{owls, strings.ToUpper(owls), "https://www.faceit.com/en/teams/" + owls, "https://www.faceit.com/en/teams/" + owls + "/leagues"} {
		r.player = nil
		// A link is understood even when the switch still says Player.
		if c, err := r.Find(ctx, in, !strings.HasPrefix(in, "https")); err != nil || len(c) > 0 {
			t.Fatalf("%s: %v %v", in, c, err)
		}
		p := r.State().Player
		var got []string
		for _, m := range p.Matches {
			got = append(got, fmt.Sprint(m.ID[2:10], " ", strings.Join(m.Maps, "+"), " ", m.Result, " ", strings.Join(m.Scores, "+")))
		}
		// The queue match with two members and three strangers is left out.
		want := "00000001 nuke Won 13-7, 00000002 ancient Won 13-7, 00000003 mirage Won 13-7, 00000005 dust2 Won 13-7"
		if s := strings.Join(got, ", "); s != want || !p.Team || p.Name != "Night Owls" || len(p.Roster) != 6 {
			t.Fatalf("got  %s\nwant %s\n%+v", s, want, p)
		}
	}
	if s := r.State().Settings; !s.PlayerTeam || s.Player != "Night Owls" {
		t.Fatal("the last lookup isn't remembered")
	}
	*broken = 1
	if _, err := r.Find(ctx, owls, true); err == nil {
		t.Fatal("a list with a member missing must not be shown as complete")
	}
}

func TestTeamNames(t *testing.T) {
	r := newRig(t)
	fakeTeams(t, r.Engine)
	ctx := context.Background()
	c, err := r.Find(ctx, " night OWLS ", true)
	if err != nil || len(c) != 2 || c[0].ID != owls || c[0].Roster[0] != "nick_o1" || r.State().Player != nil {
		t.Fatalf("two teams share the name, the fuller one goes first: %+v %v", c, err)
	}
	if c, err = r.Find(ctx, "river six", true); err != nil || len(c) != 0 || r.State().Player.Name != "River Six" {
		t.Fatalf("a unique name needs no question: %+v %v", c, err)
	}
	if c, err = r.Find(ctx, "river", true); err != nil || len(c) != 1 {
		t.Fatalf("half a name should ask: %+v %v", c, err)
	}
	for in, why := range map[string]string{"nobody": "no CS2 team", "": "type a team name", "eeeeeeee-1111-4222-8333-444444444444": "switch to Player", old: "no members"} {
		if _, err := r.Find(ctx, in, true); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: %v", in, err)
		}
	}
	if _, err := r.Find(ctx, owls, false); err == nil || !strings.Contains(err.Error(), "switch to Team") {
		t.Errorf("a team ID in player mode: %v", err)
	}
}
