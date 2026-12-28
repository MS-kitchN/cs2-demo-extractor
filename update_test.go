package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

type release struct {
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Body       string  `json:"body"`
	Assets     []asset `json:"assets"`
}

func fakeGitHub(t *testing.T, list *[]release, files map[string][]byte) *Updater {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+updateRepo+"/releases", func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(*list) })
	mux.HandleFunc("/dl/{name}", func(w http.ResponseWriter, r *http.Request) { w.Write(files[r.PathValue("name")]) })
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "https://example.com/x.zip", 302) })
	s := httptest.NewServer(mux)
	old := updateAPI
	updateAPI = s.URL
	t.Cleanup(func() { s.Close(); updateAPI = old })
	return NewUpdater(func() {})
}

func digest(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

func TestUpdateCheck(t *testing.T) {
	zipOf := func(v string) []asset {
		return []asset{{"notes.txt", "x", "", 1}, {"cs2-demo-extractor-v" + v + ".zip", updateAPI, "sha256:x", 1}}
	}
	for _, c := range []struct {
		name string
		list []release
		want string
	}{
		{"nothing published", nil, ""},
		{"the mistyped v1.10 tag of version 1.1.0", []release{{Tag: "v1.10", Assets: zipOf("1.1.0")}}, ""},
		{"same version", []release{{Tag: "v" + version, Assets: zipOf(version)}}, ""},
		{"newest wins, whatever the order", []release{{Assets: zipOf("1.9.0")}, {Assets: zipOf("1.10.0")}, {Assets: zipOf("1.3.0")}}, "1.10.0"},
		{"tests aren't offered", []release{{Prerelease: true, Assets: zipOf("9.0.0")}, {Draft: true, Assets: zipOf("9.0.1")}}, ""},
		{"no program attached", []release{{Tag: "v9.0.0"}}, ""},
		{"wrong file name", []release{{Assets: []asset{{Name: "cs2-demo-extractor-v9.zip"}, {Name: "x-cs2-demo-extractor-v9.0.0.zip"}}}}, ""},
	} {
		u := fakeGitHub(t, &c.list, nil)
		if err := u.Check(context.Background()); err != nil || u.State().Version != c.want {
			t.Errorf("%s: got %q %v, want %q", c.name, u.State().Version, err, c.want)
		}
	}
}

func TestUpdateRefusals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the new program")
	}
	prog := func(v string) []byte { return []byte("#!/bin/sh\necho " + v + "\n") }
	good := zipped(map[string][]byte{"cs2-demo-extractor-v9.0.0/" + exeName: prog("9.0.0")})
	for _, c := range []struct {
		name string
		data []byte
		sum  string
		url  string
		why  string // "" = must install
	}{
		{"good", good, digest(good), "", ""},
		{"changed on the way", good, digest([]byte("x")), "", "checksum"},
		{"no checksum", good, "", "", "checksum"},
		{"sent elsewhere", good, digest(good), "/away", "other than GitHub"},
		{"other site", good, digest(good), "http://example.com/x.zip", "only come from GitHub"},
		{"not a zip", []byte("hello"), digest([]byte("hello")), "", "doesn't hold"},
		{"wrong version inside", nil, "", "", "calls itself"},
		{"program that crashes", nil, "", "", "doesn't start"},
	} {
		switch c.name {
		case "wrong version inside":
			c.data = zipped(map[string][]byte{exeName: prog("1.1.0")})
			c.sum = digest(c.data)
		case "program that crashes":
			c.data = zipped(map[string][]byte{exeName: []byte("#!/bin/sh\nexit 3\n")})
			c.sum = digest(c.data)
		}
		list := []release{}
		u := fakeGitHub(t, &list, map[string][]byte{"z": c.data})
		switch {
		case c.url == "":
			c.url = updateAPI + "/dl/z"
		case strings.HasPrefix(c.url, "/"):
			c.url = updateAPI + c.url
		}
		list = append(list, release{Assets: []asset{{"cs2-demo-extractor-v9.0.0.zip", c.url, c.sum, len(c.data)}}})
		if err := u.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(t.TempDir(), "app.exe")
		os.WriteFile(exe, []byte("old program"), 0o755)
		err := u.Install(context.Background(), exe)
		now, _ := os.ReadFile(exe)
		if c.why == "" {
			if err != nil || string(now) != string(prog("9.0.0")) || <-u.restart != exe {
				t.Errorf("%s: %v", c.name, err)
			}
			if err := unswap(exe); err != nil {
				t.Error(err)
			}
			if now, _ = os.ReadFile(exe); string(now) != "old program" {
				t.Error("going back didn't work")
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.why) || string(now) != "old program" {
			t.Errorf("%s: %v, program now %q", c.name, err, now)
		}
		if l, _ := os.ReadDir(filepath.Dir(exe)); len(l) != 1 {
			t.Errorf("%s left files behind", c.name)
		}
	}
}
