package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var page []byte

// Hub sends engine events to open windows.
type Hub struct {
	mu      sync.Mutex
	clients map[chan []byte]bool
	changed time.Time // when the last window came or went
}

func (h *Hub) Emit(kind string, data any) {
	b, err := json.Marshal(map[string]any{"kind": kind, "data": data})
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c <- b:
		default: // too slow: drop it, the page reconnects and gets the full state
			delete(h.clients, c)
			close(c)
		}
	}
}

func (h *Hub) join() chan []byte {
	c := make(chan []byte, 512)
	h.mu.Lock()
	h.clients[c], h.changed = true, time.Now()
	h.mu.Unlock()
	return c
}

func (h *Hub) leave(c chan []byte) {
	h.mu.Lock()
	delete(h.clients, c)
	h.changed = time.Now()
	h.mu.Unlock()
}

// Alone tells how long no window has been open.
func (h *Hub) Alone() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) > 0 {
		return 0
	}
	return time.Since(h.changed)
}

const cookieName = "cs2demos"

// Handler serves the window. Only this computer can connect, and every request
// needs the random token that was handed to the window at launch, so other
// programs and web pages can't drive the app.
func Handler(e *Engine, hub *Hub, token, host string) http.Handler {
	mux := http.NewServeMux()
	same := func(s string) bool { return subtle.ConstantTimeCompare([]byte(s), []byte(token)) == 1 }

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if t := r.URL.Query().Get("t"); t != "" && same(t) {
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no streaming", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		c := hub.join()
		defer hub.leave(c)
		send := func(b []byte) { w.Write([]byte("data: ")); w.Write(b); w.Write([]byte("\n\n")); fl.Flush() }
		first, _ := json.Marshal(map[string]any{"kind": "state", "data": e.State()})
		send(first)
		beat := time.NewTicker(5 * time.Second)
		defer beat.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case b, ok := <-c:
				if !ok {
					return
				}
				send(b)
			case <-beat.C:
				if _, err := w.Write([]byte(": beat\n\n")); err != nil {
					return
				}
				fl.Flush()
			}
		}
	})
	post := func(path string, fn func(r *http.Request, in map[string]json.RawMessage) (any, error)) {
		mux.HandleFunc("POST /api/"+path, func(w http.ResponseWriter, r *http.Request) {
			in := map[string]json.RawMessage{}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			out, err := fn(r, in)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(422)
				out = map[string]string{"error": err.Error()}
			}
			json.NewEncoder(w).Encode(out)
		})
	}
	ok := map[string]bool{"ok": true}
	str := func(m json.RawMessage) string { var s string; _ = json.Unmarshal(m, &s); return s }

	post("settings", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		s := e.State().Settings
		s.Look = Look{} // changed with "look" only
		b, _ := json.Marshal(in)
		if err := json.Unmarshal(b, &s); err != nil {
			return nil, errors.New("bad settings")
		}
		rescan, err := e.Configure(s)
		if err != nil {
			return nil, err
		}
		if rescan {
			return ok, e.Scan()
		}
		e.push()
		return ok, nil
	})
	post("look", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		l := e.State().Settings.Look
		b, _ := json.Marshal(in)
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, errors.New("bad settings")
		}
		if err := e.SetLook(l); err != nil {
			return nil, err
		}
		e.push()
		return ok, nil
	})
	post("hide", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		var ids []int
		if json.Unmarshal(in["ids"], &ids) != nil {
			return nil, errors.New("bad list")
		}
		return ok, e.Hide(ids)
	})
	post("unhide", func(*http.Request, map[string]json.RawMessage) (any, error) { return ok, e.Unhide() })
	post("clean", func(*http.Request, map[string]json.RawMessage) (any, error) {
		n, err := e.Clean()
		return map[string]int{"removed": n}, err
	})
	post("update/check", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		return ok, e.update.Check(r.Context())
	})
	post("update/install", func(*http.Request, map[string]json.RawMessage) (any, error) { return ok, e.InstallUpdate() })
	post("update/page", func(*http.Request, map[string]json.RawMessage) (any, error) { return ok, e.open(releasesPage) })
	post("scan", func(*http.Request, map[string]json.RawMessage) (any, error) { return ok, e.Scan() })
	post("run", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		var ids []int
		if json.Unmarshal(in["ids"], &ids) != nil {
			return nil, errors.New("bad list")
		}
		return ok, e.Run(ids)
	})
	post("stop", func(*http.Request, map[string]json.RawMessage) (any, error) { e.Stop(); return ok, nil })
	post("watch", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		var on bool
		_ = json.Unmarshal(in["on"], &on)
		return ok, e.SetAuto(on)
	})
	post("key", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := e.SetKey(ctx, str(in["key"])); err != nil {
			return nil, err
		}
		return ok, e.Scan()
	})
	post("find", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		var team bool
		_ = json.Unmarshal(in["team"], &team)
		choices, err := e.Find(ctx, str(in["name"]), team)
		return map[string]any{"choices": choices}, err
	})
	post("rooms", func(r *http.Request, in map[string]json.RawMessage) (any, error) {
		var ids []string
		if json.Unmarshal(in["ids"], &ids) != nil {
			return nil, errors.New("bad list")
		}
		n, err := e.OpenRooms(ids)
		return map[string]int{"opened": n}, err
	})
	post("open", func(*http.Request, map[string]json.RawMessage) (any, error) {
		p := e.State().Settings.Out
		if _, err := os.Stat(p); err != nil {
			return nil, errors.New("the folder is created with the first extracted demo")
		}
		return ok, openFolder(p)
	})
	post("browse", func(r *http.Request, in map[string]json.RawMessage) (any, error) { return browse(str(in["path"])) })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host { // blocks DNS rebinding
			http.Error(w, "wrong host", 403)
			return
		}
		c, err := r.Cookie(cookieName)
		entering := r.Method == "GET" && r.URL.Path == "/" && same(r.URL.Query().Get("t"))
		if !entering && (err != nil || !same(c.Value)) {
			http.Error(w, "Open the app again from its icon.", 403)
			return
		}
		if r.Method == "POST" {
			if o := r.Header.Get("Origin"); r.Header.Get("X-App") != "1" || (o != "" && o != "http://"+host) {
				http.Error(w, "forbidden", 403)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

type listing struct {
	Path   string   `json:"path"`
	Parent string   `json:"parent"`
	Dirs   []string `json:"dirs"`
	Places []place  `json:"places"`
	Demos  int      `json:"demos"`
	Asked  string   `json:"asked,omitempty"` // set when that folder doesn't exist yet
}

type place struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// browse lists folders for the folder picker.
func browse(p string) (any, error) {
	p = strings.Trim(strings.TrimSpace(p), `"`)
	if p == "" {
		p = downloadsDir()
	}
	if !filepath.IsAbs(p) {
		return nil, errors.New("use a full folder path")
	}
	p = filepath.Clean(p)
	asked := p
	for { // the folder may not exist yet: show the nearest one that does
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			break
		}
		up := filepath.Dir(p)
		if up == p {
			return nil, errors.New("that folder doesn't exist")
		}
		p = up
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		return nil, errors.New("Windows doesn't allow opening that folder")
	}
	l := listing{Path: p, Dirs: []string{}}
	if asked != p {
		l.Asked = asked
	}
	if up := filepath.Dir(p); up != p {
		l.Parent = up
	}
	for _, d := range ents {
		n := d.Name()
		if d.IsDir() {
			if !strings.HasPrefix(n, ".") && !strings.HasPrefix(n, "$") {
				l.Dirs = append(l.Dirs, filepath.Join(p, n))
			}
		} else if looksLikeDemo(n) {
			l.Demos++
		}
	}
	sort.Slice(l.Dirs, func(i, j int) bool { return strings.ToLower(l.Dirs[i]) < strings.ToLower(l.Dirs[j]) })
	l.Places = append(l.Places, place{"Downloads", downloadsDir()})
	if h, err := os.UserHomeDir(); err == nil {
		for _, n := range []string{"Desktop", "Documents", "Videos"} {
			if _, err := os.Stat(filepath.Join(h, n)); err == nil {
				l.Places = append(l.Places, place{n, filepath.Join(h, n)})
			}
		}
	}
	for _, r := range roots() {
		l.Places = append(l.Places, place{r, r})
	}
	return l, nil
}
