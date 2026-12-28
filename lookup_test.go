package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeProfile answers like the FACEIT Data API for one player, kitchN.
func fakeProfile(t *testing.T, e *Engine) *[]string {
	var asked []string
	now := time.Now().Unix()
	item := func(n int, winner, side string) string {
		other := map[string]string{"faction1": "faction2", "faction2": "faction1"}[side]
		return fmt.Sprintf(`{"match_id":"%s","competition_name":"Europe 5v5","started_at":%d,"finished_at":%d,"results":{"winner":"%s","score":{"faction1":1,"faction2":0}},
		"teams":{"%s":{"nickname":"team_kitchN","players":[{"player_id":"p1","nickname":"kitchN"}]},"%s":{"nickname":"team_other","players":[{"player_id":"p2","nickname":"x"}]}}}`,
			id(n), now-int64(n)*3600, now-int64(n)*3600+2400, winner, side, other)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/players", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("nickname") != "kitchN" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"player_id":"p1","nickname":"kitchN"}`)
	})
	mux.HandleFunc("/search/players", func(w http.ResponseWriter, r *http.Request) {
		switch strings.ToLower(r.URL.Query().Get("nickname")) {
		case "kitchn":
			fmt.Fprint(w, `{"items":[{"player_id":"p9","nickname":"kitchN2"},{"player_id":"p1","nickname":"kitchN"}]}`)
		case "kitch":
			fmt.Fprint(w, `{"items":[{"player_id":"p9","nickname":"kitchN2"}]}`)
		default:
			fmt.Fprint(w, `{"items":[]}`)
		}
	})
	mux.HandleFunc("/players/p1/history", func(w http.ResponseWriter, r *http.Request) {
		// Oldest first, to check the sorting. Match 3 is a series.
		fmt.Fprintf(w, `{"items":[%s,%s,%s,%s,{"match_id":"../../evil"}]}`, item(4, "faction2", "faction1"), item(3, "faction1", "faction1"), item(2, "faction1", "faction2"), item(1, "faction1", "faction1"))
	})
	mux.HandleFunc("/players/p1/games/cs2/stats", func(w http.ResponseWriter, r *http.Request) {
		s := func(n int, round, m, score string) string {
			return fmt.Sprintf(`{"stats":{"Match Id":"%s","Match Round":"%s","Map":"%s","Score":"%s","Kills":"20"}}`, id(n), round, m, score)
		}
		fmt.Fprintf(w, `{"items":[%s,%s,%s,%s]}`, s(1, "1", "de_mirage", "9 / 13"), s(2, "1", "de_nuke", "13 / 4"), s(3, "2", "de_anubis", "13 / 11"), s(3, "1", "de_inferno", "10 / 13"))
	})
	mux.HandleFunc("/matches/"+id(4)+"/stats", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"rounds":[{"match_round":"1","round_stats":{"Map":"de_ancient","Score":"16 / 14"}}]}`)
	})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	e.faceit.Base, e.key = s.URL, "good"
	e.faceit.SetKey("good")
	e.open = func(u string) error { asked = append(asked, u); return nil }
	return &asked
}

func TestFindPlayer(t *testing.T) {
	r := newRig(t)
	fakeProfile(t, r.Engine)
	ctx := context.Background()
	for _, n := range []string{"kitchN", " KITCHN ", "https://www.faceit.com/en/players/kitchN", "https://www.faceit.com/en/players/kitchN/stats/cs2"} {
		if _, err := r.Find(ctx, n, false); err != nil {
			t.Fatalf("%q: %v", n, err)
		}
	}
	var got []string
	for _, m := range r.State().Player.Matches {
		got = append(got, strings.Join(m.Maps, "+")+" "+m.Result+" "+strings.Join(m.Scores, "+"))
	}
	want := "mirage Won 13-9, nuke Lost 4-13, inferno+anubis Won 13-10+13-11, ancient Lost 14-16"
	if s := strings.Join(got, ", "); s != want {
		t.Fatalf("got  %s\nwant %s", s, want)
	}
	if _, err := r.Find(ctx, "kitch", false); err == nil || !strings.Contains(err.Error(), "kitchN2") {
		t.Fatalf("near miss gave %v", err)
	}
	if _, err := r.Find(ctx, "nobody", false); err == nil {
		t.Fatal("an unknown name must fail")
	}
	if _, err := r.Find(ctx, " ", false); err == nil {
		t.Fatal("an empty name must fail")
	}
}

func TestLookupKnowsWhatYouHave(t *testing.T) {
	r := newRig(t)
	fakeProfile(t, r.Engine)
	if _, err := r.Find(context.Background(), "kitchN", false); err != nil {
		t.Fatal(err)
	}
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.scan()
	if m := r.State().Player.Matches[0]; !m.Listed || m.Have != 0 {
		t.Fatalf("after the scan: %+v", m)
	}
	// The match time comes from the lookup: no further request is needed.
	r.faceit.Base = "http://127.0.0.1:1"
	r.all()
	if m := r.State().Player.Matches[0]; m.Listed || m.Have != 1 {
		t.Fatalf("after extracting: %+v", m)
	}
	if d := r.demos()[0]; strings.Contains(d, "dl") {
		t.Fatalf("name should have the match date: %s", d)
	}
}

func TestOpenRooms(t *testing.T) {
	r := newRig(t)
	urls := fakeProfile(t, r.Engine)
	if _, err := r.OpenRooms([]string{id(1)}); err == nil {
		t.Fatal("must look up a player first")
	}
	r.Find(context.Background(), "kitchN", false)
	if _, err := r.OpenRooms([]string{"calc.exe", "../../evil", id(77)}); err == nil || len(*urls) != 0 {
		t.Fatalf("only looked-up matches may be opened, got %v", *urls)
	}
	n, err := r.OpenRooms([]string{id(1), id(3)})
	if err != nil || n != 2 || (*urls)[0] != "https://www.faceit.com/en/cs2/room/"+id(1) {
		t.Fatalf("%d %v %v", n, err, *urls)
	}
	if s := r.State(); !s.Watching || !s.Player.Matches[0].Opened || s.Player.Matches[1].Opened {
		t.Fatal("opening rooms should turn on automatic extraction and mark the matches")
	}
}
