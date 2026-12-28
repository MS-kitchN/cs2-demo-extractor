package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
)

// ---- building blocks ----

func field(num int, s string) []byte {
	b := binary.AppendUvarint(nil, uint64(num<<3|2))
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func command(kind int, body []byte) []byte {
	b := binary.AppendUvarint(nil, uint64(kind))
	b = binary.AppendUvarint(b, 0xFFFFFFFF) // tick -1, as in real demos
	b = binary.AppendUvarint(b, uint64(len(body)))
	return append(b, body...)
}

// fakeDemo has the same layout as a real one: header, data, closing info block.
func fakeDemo(mapName string, minutes float64, filler int, packed bool) []byte {
	head := append(field(1, "PBDEMS2\x00"), field(3, "FACEIT.com test server")...)
	head = append(head, field(5, mapName)...)
	kind := kindHeader
	if packed {
		head, kind = snappy.Encode(nil, head), kind|flagSnappy
	}
	b := make([]byte, 16)
	copy(b, magicCS2)
	b = append(b, command(kind, head)...)
	junk := make([]byte, filler)
	rand.New(rand.NewSource(1)).Read(junk)
	b = append(b, command(7, junk)...)
	binary.LittleEndian.PutUint32(b[8:], uint32(len(b)))
	info := binary.LittleEndian.AppendUint32([]byte{1<<3 | 5}, math.Float32bits(float32(minutes*60)))
	return append(b, command(kindInfo, info)...)
}

func zst(b []byte) []byte {
	w, _ := zstd.NewWriter(nil)
	return w.EncodeAll(b, nil)
}

func gz(b []byte) []byte {
	var o bytes.Buffer
	w := gzip.NewWriter(&o)
	w.Write(b)
	w.Close()
	return o.Bytes()
}

func zipped(files map[string][]byte) []byte {
	var o bytes.Buffer
	w := zip.NewWriter(&o)
	for n, b := range files {
		f, _ := w.Create(n)
		f.Write(b)
	}
	w.Close()
	return o.Bytes()
}

var dlTime = time.Date(2026, 12, 24, 15, 0, 0, 0, time.Local)

type rig struct {
	*testing.T
	*Engine
	in, out string
}

func newRig(t *testing.T) *rig {
	d := t.TempDir()
	r := &rig{T: t, in: filepath.Join(d, "in put"), out: filepath.Join(d, "out")}
	os.MkdirAll(r.in, 0o755)
	r.Engine = NewEngine(filepath.Join(d, "cfg"), func(string, any) {})
	r.set.In, r.set.Out = r.in, r.out
	return r
}

func (r *rig) put(name string, b []byte) string {
	p := filepath.Join(r.in, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		r.Fatal(err)
	}
	os.Chtimes(p, dlTime, dlTime)
	return p
}

func (r *rig) follow() (stop func()) {
	c, done := make(chan struct{}), make(chan struct{})
	go func() { r.Follow(20*time.Millisecond, c); close(done) }()
	return func() { close(c); <-done }
}

func (r *rig) until(what string, ok func() bool) {
	r.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.Fatalf("never happened: %s", what)
}

func (r *rig) idle() {
	r.Helper()
	for i := 0; r.Busy(); i++ {
		if i > 2000 {
			r.Fatal("job never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (r *rig) scan() []Item {
	r.Helper()
	if err := r.Scan(); err != nil {
		r.Fatal(err)
	}
	r.idle()
	return r.State().Items
}

func (r *rig) all() []Item {
	r.Helper()
	var ids []int
	for _, i := range r.scan() {
		if i.Status == stReady {
			ids = append(ids, i.ID)
		}
	}
	if err := r.Engine.Run(ids); err != nil {
		r.Fatal(err)
	}
	r.idle()
	return r.State().Items
}

func (r *rig) demos() []string {
	var out []string
	filepath.Walk(r.out, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && !strings.HasPrefix(fi.Name(), "demo") {
			rel, _ := filepath.Rel(r.out, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

func (r *rig) want(files ...string) {
	r.Helper()
	if got := strings.Join(r.demos(), " "); got != strings.Join(files, " ") {
		r.Fatalf("output folder holds\n  %s\nwant\n  %s", got, strings.Join(files, " "))
	}
}

func id(n int) string { return fmt.Sprintf("1-%08x-aaaa-4bbb-8ccc-0123456789ab", n) }

// ---- tests ----

func TestEveryArchiveType(t *testing.T) {
	r := newRig(t)
	demo := fakeDemo("de_mirage", 41, 300_000, false)
	r.put(id(1)+"-1-1.dem.zst", zst(demo))
	r.put(id(2)+"-1-1.dem.gz", gz(fakeDemo("de_nuke", 33, 9000, true)))
	r.put("scrim.zip", zipped(map[string][]byte{"a/" + id(3) + "-1-1.dem": fakeDemo("de_ancient", 20, 50, false), id(4) + "-2-1.dem.zst": zst(fakeDemo("cs_office", 20, 50, false)), "readme.txt": []byte("x")}))
	r.put(id(5)+"-1-1.dem", fakeDemo("workshop/123/de_cache", 9, 50, false))
	r.put("holiday.zip", zipped(map[string][]byte{"pic.jpg": []byte("x")}))
	r.put("backup.gz", gz([]byte("not a demo at all, just text")))
	r.all()
	r.want("ancient_2026-12-24dl_00000003.dem", "cache_2026-12-24dl_00000005.dem", "mirage_2026-12-24dl_00000001.dem",
		"nuke_2026-12-24dl_00000002.dem", "office_2026-12-24dl_00000004-m2.dem")
	got, _ := os.ReadFile(filepath.Join(r.out, "mirage_2026-12-24dl_00000001.dem"))
	if !bytes.Equal(got, demo) {
		t.Fatal("extracted demo differs from the original")
	}
	if fi, _ := os.Stat(filepath.Join(r.out, "mirage_2026-12-24dl_00000001.dem")); !fi.ModTime().Equal(dlTime) {
		t.Fatal("file time wasn't kept")
	}
	if _, err := os.Stat(filepath.Join(r.in, id(1)+"-1-1.dem.zst")); err != nil {
		t.Fatal("archives must stay unless asked otherwise")
	}
	f, _ := os.Open(filepath.Join(r.out, csvFile))
	rows, err := csv.NewReader(f).ReadAll()
	f.Close()
	if err != nil || len(rows) != 6 || rows[1][5] == "0" {
		t.Fatalf("csv: %v %v", err, rows)
	}
	// Second run: nothing left to do.
	for _, i := range r.scan() {
		if i.Status != stSkip {
			t.Fatalf("%s should be skipped, is %s", i.Original, i.Status)
		}
	}
}

func TestDamagedDownloads(t *testing.T) {
	r := newRig(t)
	whole := zst(fakeDemo("de_train", 30, 2_000_000, false))
	r.put(id(1)+"-1-1.dem.zst", whole[:len(whole)/2])
	r.put(id(2)+"-1-1.dem.zst", []byte("<html>Access denied</html>"))
	raw := fakeDemo("de_train", 30, 5000, false)
	r.put(id(3)+"-1-1.dem", raw[:3000])
	r.put("old.dem", append([]byte("HL2DEMO\x00"), make([]byte, 2000)...))
	r.put("empty.dem", nil)
	flip := bytes.Clone(whole)
	flip[len(flip)/2] ^= 0xff
	r.put(id(4)+"-1-1.dem.zst", flip)
	r.put(id(5)+"-1-1.dem.zst", zst(raw[:3000])) // intact archive, cut-off demo
	r.put("ok.dem.zst", zst(raw))
	n := 0
	for _, i := range r.all() {
		if i.Status == stError {
			n++
			if i.Note == "" {
				t.Errorf("%s failed without saying why", i.Original)
			}
			t.Log(i.Original, "=>", i.Note)
		}
	}
	if n != 7 {
		t.Fatalf("%d problems reported, want 7", n)
	}
	r.want("train_2026-12-24dl.dem") // and no temp files
}

func TestDuplicatesAndClashes(t *testing.T) {
	r := newRig(t)
	d := zst(fakeDemo("de_dust2", 30, 100, false))
	r.put(id(1)+"-1-1.dem.zst", d)
	r.put(id(1)+"-1-1 (1).dem.zst", d)
	r.put("monday.dem.zst", d) // no match ID: same name as the next one
	r.put("tuesday.dem.zst", d)
	os.MkdirAll(r.out, 0o755)
	os.WriteFile(filepath.Join(r.out, "dust2_2026-12-24dl.dem"), []byte("someone else's"), 0o644)
	r.all()
	r.want("dust2_2026-12-24dl.dem", "dust2_2026-12-24dl_00000001.dem", "dust2_2026-12-24dl_2.dem", "dust2_2026-12-24dl_3.dem")
	if b, _ := os.ReadFile(filepath.Join(r.out, "dust2_2026-12-24dl.dem")); string(b) != "someone else's" {
		t.Fatal("an existing file was overwritten")
	}
}

func TestMoveArchivesAndMapFolders(t *testing.T) {
	r := newRig(t)
	r.set.After, r.set.ByMap = afterMove, true
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	files := map[string][]byte{}
	for i := range 6 {
		files[id(10+i)+"-1-1.dem"] = fakeDemo("de_inferno", 30, 100+i, false)
	}
	r.put("pack.zip", zipped(files))
	r.all()
	if n := len(r.demos()); n != 7 || !strings.HasPrefix(r.demos()[0], "inferno/") {
		t.Fatalf("got %v", r.demos())
	}
	for _, n := range []string{id(1) + "-1-1.dem.zst", "pack.zip"} {
		if _, err := os.Stat(filepath.Join(r.in, doneFolder, n)); err != nil {
			t.Error(err)
		}
	}
	r.set.Subfolders = true
	if l := r.scan(); len(l) != 0 {
		t.Fatalf("finished archives were found again: %v", l)
	}
}

func fakeFaceit(t *testing.T, e *Engine, code *int) *int {
	calls := 0
	var mu sync.Mutex
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if q.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(401)
			return
		}
		if *code != 200 {
			w.WriteHeader(*code)
			return
		}
		if strings.HasSuffix(q.URL.Path, id(9)) {
			w.WriteHeader(404)
			return
		}
		when := time.Date(2026, 12, 20, 23, 50, 0, 0, time.Local).Unix()
		fmt.Fprintf(w, `{"started_at":%d,"finished_at":%d,"teams":{"faction1":{"name":"Night Owls"},"faction2":{"name":"=évil/../x"}},"voting":null}`, when, when+3000)
	}))
	t.Cleanup(s.Close)
	e.faceit.Base = s.URL
	return &calls
}

func TestFaceitDates(t *testing.T) {
	r := newRig(t)
	code := 200
	calls := fakeFaceit(t, r.Engine, &code)
	r.set.Template = "{map}_{date}[_{team1}_vs_{team2}]_{id}"
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.put(id(9)+"-1-1.dem.zst", zst(fakeDemo("de_nuke", 30, 100, false)))
	// First without a key, then the key arrives and the name is corrected.
	r.all()
	r.want("mirage_2026-12-24dl_00000001.dem", "nuke_2026-12-24dl_00000009.dem")
	if err := r.SetKey(context.Background(), "bad"); err != errKey {
		t.Fatalf("bad key gave %v", err)
	}
	if err := r.SetKey(context.Background(), " good\n"); err != nil {
		t.Fatal(err)
	}
	r.all()
	r.want("mirage_2026-12-20_Night_Owls_vs_vil_.._x_00000001.dem", "nuke_2026-12-24dl_00000009.dem")
	*calls = 0 // from here on only the unknown match may be asked for
	r.put(id(1)+"-1-1 (2).dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.scan()
	if *calls != 2 {
		t.Fatalf("%d calls, want 2 (the loose archive and the extracted demo of the unknown match)", *calls)
	}
	b, _ := os.ReadFile(filepath.Join(r.out, csvFile))
	if !strings.Contains(string(b), "'=évil") || !strings.Contains(string(b), "23:50") {
		t.Fatalf("csv: %s", b)
	}
}

func TestFaceitDown(t *testing.T) {
	r := newRig(t)
	code := 400
	calls := fakeFaceit(t, r.Engine, &code)
	r.key = "good"
	r.faceit.SetKey("good")
	for i := range 40 {
		r.put(id(i+100)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	}
	r.all()
	if len(r.demos()) != 40 {
		t.Fatal("an unreachable FACEIT must not block extraction")
	}
	if *calls > 8 {
		t.Fatalf("%d calls after the first failure", *calls)
	}
}

func TestStop(t *testing.T) {
	r := newRig(t)
	big := zst(fakeDemo("de_mirage", 30, 30_000_000, false))
	for i := range 20 {
		r.put(id(i+1)+"-1-1.dem.zst", big)
	}
	var ids []int
	for _, i := range r.scan() {
		ids = append(ids, i.ID)
	}
	r.Engine.Run(ids)
	time.Sleep(60 * time.Millisecond)
	r.Stop()
	r.idle()
	done := 0
	for _, i := range r.State().Items {
		if i.Status == stDone {
			done++
		} else if i.Status != stReady {
			t.Fatalf("%s left as %s", i.Original, i.Status)
		}
	}
	if done == 20 || len(r.demos()) != done {
		t.Fatalf("%d done, folder has %v", done, r.demos())
	}
	r.all()
	if len(r.demos()) != 20 {
		t.Fatal("couldn't resume")
	}
}

func TestWatch(t *testing.T) {
	r := newRig(t)
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.scan()
	r.SetAuto(true)
	defer r.follow()()
	time.Sleep(100 * time.Millisecond)
	b := zst(fakeDemo("de_nuke", 30, 100_000, false))
	p := filepath.Join(r.in, id(2)+"-1-1.dem.zst")
	f, _ := os.Create(p)
	for i := 0; i < len(b); i += 20_000 { // arrives in pieces
		f.Write(b[i:min(len(b), i+20_000)])
		time.Sleep(15 * time.Millisecond)
	}
	f.Close()
	for i := 0; len(r.demos()) == 0 && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	r.idle()
	d := r.demos()
	if len(d) != 1 || !strings.HasPrefix(d[0], "nuke_") {
		t.Fatalf("got %v", d)
	}
}

func TestNames(t *testing.T) {
	p := NameParts{Map: "mirage", ID: "8f3c21ab", When: time.Date(2026, 1, 2, 3, 4, 0, 0, time.Local), Confirmed: true}
	for tpl, want := range map[string]string{
		"":                           "mirage_2026-01-02_8f3c21ab",
		"{date}_{time}_{map}":        "2026-01-02_0304_mirage",
		"{map}[_{team1}_vs_{team2}]": "mirage",
		"../../{map}":                "mirage",
		`C:\x <{map}>?`:              "C_x_mirage",
		"con":                        "demo_con",
		"{team1}":                    "demo",
		strings.Repeat("a", 300):     strings.Repeat("a", 120),
	} {
		if got := BuildName(tpl, p); got != want {
			t.Errorf("%q: got %q, want %q", tpl, got, want)
		}
	}
	for raw, want := range map[string]string{"de_mirage": "mirage", "CS_Italy": "italy", "workshop/1/de_x": "x", "..": "unknown-map", "de_": "de"} {
		if got := shortMap(raw); got != want {
			t.Errorf("map %q: got %q, want %q", raw, got, want)
		}
	}
	if m := parseFaceit("1-CB038819-b0d0-4471-b25c-0e7468ab1eb1-2-1 (3).dem.gz"); m.ID != "1-cb038819-b0d0-4471-b25c-0e7468ab1eb1" || m.Short() != "cb038819-m2" {
		t.Errorf("faceit id: %+v", m)
	}
}

func TestOnlyTheWindowCanConnect(t *testing.T) {
	r := newRig(t)
	hub := &Hub{clients: map[chan []byte]bool{}}
	h := Handler(r.Engine, hub, "secret", "127.0.0.1:5")
	try := func(method, path, host, cookie, origin string, app bool) int {
		q := httptest.NewRequest(method, path, strings.NewReader("{}"))
		q.Host = host
		if cookie != "" {
			q.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		}
		if origin != "" {
			q.Header.Set("Origin", origin)
		}
		if app {
			q.Header.Set("X-App", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, q)
		io.Copy(io.Discard, w.Body)
		return w.Code
	}
	const me = "127.0.0.1:5"
	for i, c := range []struct{ got, want int }{
		{try("GET", "/?t=secret", me, "", "", false), 303},
		{try("GET", "/?t=wrong", me, "", "", false), 403},
		{try("GET", "/", me, "", "", false), 403},
		{try("GET", "/", me, "secret", "", false), 200},
		{try("GET", "/", "evil.com", "secret", "", false), 403},
		{try("POST", "/api/stop", me, "secret", "http://"+me, true), 200},
		{try("POST", "/api/stop", me, "secret", "http://evil.com", true), 403},
		{try("POST", "/api/stop", me, "secret", "", false), 403},
		{try("POST", "/api/stop", me, "", "", true), 403},
	} {
		if c.got != c.want {
			t.Errorf("case %d: %d, want %d", i, c.got, c.want)
		}
	}
}
