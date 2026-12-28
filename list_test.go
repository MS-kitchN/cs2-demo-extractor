package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (r *rig) bin() *[]string {
	var got []string
	r.recycle = func(paths []string) error {
		for _, p := range paths {
			got = append(got, filepath.Base(p))
			if err := os.Remove(p); err != nil {
				return err
			}
		}
		return nil
	}
	return &got
}

func TestListFollowsTheFolder(t *testing.T) {
	r := newRig(t)
	a := r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.put(id(2)+"-1-1.dem.zst", zst(fakeDemo("de_nuke", 30, 100, false)))
	if n := len(r.scan()); n != 2 {
		t.Fatal(n)
	}
	defer r.follow()()
	os.Remove(a)
	r.until("the deleted demo leaves the list", func() bool { return len(r.State().Items) == 1 })
	r.put(id(3)+"-1-1.dem.zst", zst(fakeDemo("de_train", 30, 100, false)))
	r.until("the new demo joins the list", func() bool { return len(r.State().Items) == 2 })
	r.idle()
	if len(r.demos()) != 0 {
		t.Fatal("nothing may be extracted without asking")
	}
}

func TestVanishedFilesAreNotFailures(t *testing.T) {
	r := newRig(t)
	a := r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.put(id(2)+"-1-1.dem.zst", zst(fakeDemo("de_nuke", 30, 100, false)))
	i := r.scan()
	os.Remove(a)
	r.Engine.Run([]int{i[0].ID, i[1].ID})
	r.idle()
	s := r.State()
	if len(s.Items) != 1 || s.Items[0].Status != stDone || strings.Contains(s.Message, "failed") || !strings.Contains(s.Message, "1 no longer") {
		t.Fatalf("%q %+v", s.Message, s.Items)
	}
}

func TestRenamedCopyIsRecognised(t *testing.T) {
	r := newRig(t)
	code := 200
	fakeFaceit(t, r.Engine, &code)
	r.key = "good"
	r.faceit.SetKey("good")
	demo := fakeDemo("de_nuke", 30, 5000, false)
	r.put(id(1)+"-1-1.dem.gz", gz(demo)) // gzip and zstd both state the unpacked size
	r.put("nuke1.dem", demo)
	r.put("other.dem", fakeDemo("de_nuke", 30, 5001, false)) // one byte longer: another match
	r.all()
	r.want("nuke_2026-12-20_00000001.dem", "nuke_2026-12-24dl.dem")
	// The same file turns up again later under yet another name.
	r.put("again.dem", demo)
	for _, i := range r.scan() {
		if i.Status != stSkip {
			t.Fatalf("%s is %s, should be recognised", i.Original, i.Status)
		}
	}
}

func TestHide(t *testing.T) {
	r := newRig(t)
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.put(id(2)+"-1-1.dem.zst", []byte("broken"))
	var bad int
	for _, i := range r.scan() {
		if i.Status == stError {
			bad = i.ID
		}
	}
	if err := r.Hide([]int{bad}); err != nil {
		t.Fatal(err)
	}
	if l := r.scan(); len(l) != 1 || r.State().Hidden != 1 {
		t.Fatalf("hidden demo came back: %+v", l)
	}
	if NewEngine(r.dir, func(string, any) {}).State().Hidden != 1 {
		t.Fatal("not remembered after a restart")
	}
	if err := r.Unhide(); err != nil {
		t.Fatal(err)
	}
	r.idle()
	if len(r.State().Items) != 2 {
		t.Fatal("didn't come back")
	}
	if _, err := os.Stat(filepath.Join(r.in, id(2)+"-1-1.dem.zst")); err != nil {
		t.Fatal("hiding must not touch the file")
	}
}

func TestCleanUp(t *testing.T) {
	r := newRig(t)
	gone := r.bin()
	d := fakeDemo("de_mirage", 30, 100, false)
	r.put(id(1)+"-1-1.dem.zst", zst(d))
	r.put(id(1)+"-1-1 (1).dem.zst", zst(d))
	r.put(id(2)+"-1-1.dem.zst", zst(fakeDemo("de_nuke", 30, 100, false)))
	r.put("mixed.zip", zipped(map[string][]byte{id(3) + "-1-1.dem": fakeDemo("de_train", 30, 100, false), "homework.docx": []byte("x")}))
	r.scan()
	if len(r.State().Leftover) != 0 {
		t.Fatal("nothing is extracted yet, so nothing may be offered for removal")
	}
	r.all()
	names := func() string {
		var n []string
		for _, l := range r.State().Leftover {
			n = append(n, l.Name)
		}
		return strings.Join(n, " ")
	}
	if n := names(); strings.Contains(n, "mixed") || len(r.State().Leftover) != 3 {
		t.Fatalf("offered: %s", n)
	}
	// The extracted copy of match 2 is deleted: its archive is the only copy left.
	for _, f := range r.demos() {
		if strings.HasPrefix(f, "nuke") {
			os.Remove(filepath.Join(r.out, f))
		}
	}
	if n, err := r.Clean(); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if strings.Contains(strings.Join(*gone, " "), id(2)) {
		t.Fatal("removed the only copy of a demo")
	}
	if len(r.State().Leftover) != 0 {
		t.Fatalf("still offered: %s", names())
	}
	if _, err := r.Clean(); err == nil {
		t.Fatal("a second clean-up has nothing to do")
	}
}

func TestRecycleAfterExtracting(t *testing.T) {
	r := newRig(t)
	gone := r.bin()
	r.set.After = afterRecycle
	r.put(id(1)+"-1-1.dem.zst", zst(fakeDemo("de_mirage", 30, 100, false)))
	r.put("mixed.zip", zipped(map[string][]byte{id(3) + "-1-1.dem": fakeDemo("de_train", 30, 100, false), "homework.docx": []byte("x")}))
	whole := zst(fakeDemo("de_nuke", 30, 900_000, false))
	r.put(id(2)+"-1-1.dem.zst", whole[:len(whole)/2])
	r.all()
	if len(*gone) != 1 || !strings.HasPrefix((*gone)[0], id(1)) {
		t.Fatalf("recycled %v", *gone)
	}
}

func TestSettings(t *testing.T) {
	r := newRig(t)
	s := r.State().Settings
	s.After = afterMove
	if again, err := r.Configure(s); err != nil || again {
		t.Fatalf("%v %v: this needs no new scan", again, err)
	}
	s.ByMap = true
	if again, err := r.Configure(s); err != nil || !again {
		t.Fatalf("%v %v: this changes the names in the list", again, err)
	}
	s.After = "shred"
	if _, err := r.Configure(s); err == nil {
		t.Fatal("unknown choice accepted")
	}
	l := defaultLook
	l.Theme, l.Scale = "light", 120
	if err := r.SetLook(l); err != nil {
		t.Fatal(err)
	}
	l.Accent = "url(x)"
	if r.SetLook(l) == nil {
		t.Fatal("unknown accent accepted")
	}
	again := NewEngine(r.dir, func(string, any) {}).State().Settings
	if again.Look.Theme != "light" || again.Look.Scale != 120 || again.After != afterMove || !again.ByMap {
		t.Fatalf("not remembered: %+v", again)
	}
}

func TestSettingsFromVersion11(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "config.json"), []byte(`{"in":"/a","out":"/b","template":"{map}_{date}[_{team1}_vs_{team2}]_{id}","byMap":true,"markDates":true,"moveArchive":true,"player":"kitchN","faceitKey":"k"}`), 0o600)
	s := NewEngine(d, func(string, any) {}).State()
	if x := s.Settings; x.In != "/a" || x.After != afterMove || !x.Loose || !x.Updates || !x.ByMap || x.Look != defaultLook || !s.HasKey {
		t.Fatalf("%+v", x)
	}
}
