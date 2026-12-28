package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const doneFolder = "Extracted archives"

// Settings are what the person can change. They are saved between runs.
type Settings struct {
	In         string `json:"in"`
	Out        string `json:"out"`
	Subfolders bool   `json:"subfolders"`
	Template   string `json:"template"`
	ByMap      bool   `json:"byMap"`      // one subfolder per map
	MarkDates  bool   `json:"markDates"`  // add "dl" to dates FACEIT didn't confirm
	After      string `json:"after"`      // what happens to an archive once it is extracted
	Loose      bool   `json:"loose"`      // also handle .dem files that are already unpacked
	Auto       bool   `json:"auto"`       // extract new downloads without asking
	Updates    bool   `json:"updates"`    // look for a new version at startup
	Player     string `json:"player"`     // last name looked up
	PlayerTeam bool   `json:"playerTeam"` // it was a team
	Look       Look   `json:"look"`
}

// Values of Settings.After.
const (
	afterKeep    = "keep"
	afterMove    = "move"    // into doneFolder
	afterRecycle = "recycle" // to the Recycle Bin
)

// Look is how the window is drawn. It is kept here and not in the browser,
// because the window gets a new address, and so an empty browser storage, at
// every start.
type Look struct {
	Theme    string `json:"theme"`  // dark, black, light or system
	Accent   string `json:"accent"` // blue, gold, green, red or violet
	Scale    int    `json:"scale"`  // text size in percent
	Compact  bool   `json:"compact"`
	MapBar   bool   `json:"mapBar"`
	Original bool   `json:"original"` // show the downloaded file's name too
	Sizes    bool   `json:"sizes"`
	Done     bool   `json:"done"` // keep the list of finished demos open
}

var defaultLook = Look{Theme: "dark", Accent: "blue", Scale: 100, MapBar: true, Sizes: true}

type savedConfig struct {
	Settings
	Key    string   `json:"faceitKey"`
	Hidden []string `json:"hidden,omitempty"`      // see hideKey
	Move   bool     `json:"moveArchive,omitempty"` // version 1.1 and older
}

// Item states.
const (
	stReady   = "ready"
	stSkip    = "skip" // already in the output folder, or a second copy
	stWorking = "working"
	stDone    = "done"
	stError   = "error"
)

// Item actions.
const (
	actExtract = "extract" // unpack an archive
	actMove    = "move"    // a loose .dem goes to the output folder
	actRename  = "rename"  // a demo in the output folder gets a better name
)

// Item is one line in the list.
type Item struct {
	ID       int     `json:"id"`
	Original string  `json:"original"`
	Action   string  `json:"action"`
	Status   string  `json:"status"`
	Note     string  `json:"note,omitempty"`
	NewName  string  `json:"newName"`
	Map      string  `json:"map"`
	Date     string  `json:"date"`
	DateFrom string  `json:"dateFrom"`
	Team1    string  `json:"team1,omitempty"`
	Team2    string  `json:"team2,omitempty"`
	Size     int64   `json:"size"`
	Full     int64   `json:"full"` // unpacked size, 0 if unknown
	Progress float64 `json:"progress"`

	src    Source
	key    string
	ref    matchRef
	server string
	info   int64
	when   time.Time
	old    *Row // for actRename: the index row being updated
}

// Engine does the work. The window only shows its state.
type Engine struct {
	dir    string // where settings live
	faceit *Faceit
	emit   func(kind string, data any)

	mu       sync.Mutex
	set      Settings
	key      string
	items    []*Item
	nextID   int
	busy     string // "", "scan" or "run"
	cancel   context.CancelFunc
	watching bool           // extract new files as they arrive
	known    map[string]sig // files that were looked at
	hidden   map[string]bool
	leftover []leftover
	message  string
	player   *Player
	open     func(url string) error     // shows a web page in the default browser
	recycle  func(paths []string) error // sends files to the Recycle Bin
	update   *Updater

	outMu sync.Mutex // index and final names in the output folder
}

func NewEngine(dir string, emit func(string, any)) *Engine {
	e := &Engine{dir: dir, emit: emit, open: openLink, recycle: recycle, known: map[string]sig{}, hidden: map[string]bool{}, faceit: NewFaceit(filepath.Join(dir, "matches.json"))}
	dl := downloadsDir()
	c := savedConfig{Settings: Settings{In: dl, Out: filepath.Join(dl, "CS2 Demos"), Template: defaultTemplate, MarkDates: true,
		After: afterKeep, Loose: true, Updates: true, Look: defaultLook}}
	if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.Move {
		c.After = afterMove
	}
	if checkLook(c.Look) != nil {
		c.Look = defaultLook
	}
	e.set, e.key, e.watching = c.Settings, c.Key, c.Auto
	for _, h := range c.Hidden {
		e.hidden[h] = true
	}
	e.update = NewUpdater(e.push)
	e.faceit.SetKey(e.key)
	return e
}

func (e *Engine) saveConfig() error { // e.mu held
	c := savedConfig{Settings: e.set, Key: e.key}
	for h := range e.hidden {
		c.Hidden = append(c.Hidden, h)
	}
	sort.Strings(c.Hidden)
	b, _ := json.MarshalIndent(c, "", " ")
	return writeFile(filepath.Join(e.dir, "config.json"), b)
}

// State is the full picture sent to the window.
type State struct {
	Version  string   `json:"version"`
	Settings Settings `json:"settings"`
	HasKey   bool     `json:"hasKey"`
	Busy     string   `json:"busy"`
	Watching bool     `json:"watching"`
	Message  string   `json:"message"`
	Free     int64    `json:"free"`
	Example  string   `json:"example"`
	Items    []Item   `json:"items"`
	Player   *Player  `json:"player"`
	Hidden   int      `json:"hidden"`

	Leftover []leftover `json:"leftover"` // archives that aren't needed any more
	Update   Update     `json:"update"`
}

func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stateLocked()
}

func (e *Engine) stateLocked() State {
	s := State{Version: version, Settings: e.set, HasKey: e.key != "", Busy: e.busy, Watching: e.watching,
		Message: e.message, Free: freeSpace(e.set.Out), Items: make([]Item, len(e.items)),
		Hidden: len(e.hidden), Leftover: append([]leftover{}, e.leftover...), Update: e.update.State()}
	s.Example = BuildName(e.set.Template, NameParts{Map: "mirage", ID: "8f3c21ab", Team1: "NightOwls", Team2: "RiverSix",
		When: time.Date(2026, 12, 21, 21, 40, 0, 0, time.Local), Confirmed: e.key != "", MarkUnconfirmed: e.set.MarkDates}) + ".dem"
	for i, it := range e.items {
		s.Items[i] = *it
	}
	if e.player != nil {
		s.Player = &Player{e.player.Name, e.player.Team, e.player.Roster, append([]Played{}, e.player.Matches...)}
	}
	return s
}

func (e *Engine) push() { e.emit("state", e.State()) }

func (e *Engine) say(format string, a ...any) {
	e.mu.Lock()
	e.message = fmt.Sprintf(format, a...)
	e.mu.Unlock()
}

var errBusy = errors.New("wait for the current job to finish, or stop it")

// Configure checks and stores new settings. It reports whether the list has to
// be built again.
func (e *Engine) Configure(s Settings) (rescan bool, err error) {
	for _, p := range []*string{&s.In, &s.Out} {
		*p = strings.Trim(strings.TrimSpace(*p), `"`)
		if *p == "" || !filepath.IsAbs(*p) {
			return false, errors.New("use a full folder path, such as C:\\Users\\you\\Downloads")
		}
		*p = filepath.Clean(*p)
	}
	if fi, err := os.Stat(s.In); err != nil || !fi.IsDir() {
		return false, fmt.Errorf("there is no folder at %s", s.In)
	}
	if strings.TrimSpace(s.Template) == "" {
		s.Template = defaultTemplate
	}
	for _, m := range tokenRe.FindAllStringSubmatch(s.Template, -1) {
		switch m[1] {
		case "map", "date", "time", "id", "team1", "team2":
		default:
			return false, fmt.Errorf("{%s} isn't a known placeholder", m[1])
		}
	}
	switch s.After {
	case afterKeep, afterMove, afterRecycle:
	default:
		return false, errors.New("pick what happens to extracted archives")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// Only these change what the list shows, the rest applies right away.
	o := e.set
	rescan = s.In != o.In || s.Out != o.Out || s.Subfolders != o.Subfolders || s.Template != o.Template ||
		s.ByMap != o.ByMap || s.MarkDates != o.MarkDates || s.Loose != o.Loose
	if rescan && e.busy != "" {
		return false, errBusy
	}
	s.Look, s.Player, s.PlayerTeam, s.Auto = o.Look, o.Player, o.PlayerTeam, o.Auto
	e.set = s
	return rescan, e.saveConfig()
}

func checkLook(l Look) error {
	in := func(v string, all ...string) bool { return slices.Contains(all, v) }
	if !in(l.Theme, "dark", "black", "light", "system") || !in(l.Accent, "blue", "gold", "green", "red", "violet") || l.Scale < 80 || l.Scale > 150 {
		return errors.New("unknown look")
	}
	return nil
}

// SetLook changes how the window is drawn. It works while demos are extracted.
func (e *Engine) SetLook(l Look) error {
	if err := checkLook(l); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.set.Look = l
	return e.saveConfig()
}

// SetKey checks a FACEIT key and stores it. An empty key removes it.
func (e *Engine) SetKey(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key != "" {
		if err := e.faceit.CheckKey(ctx, key); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy != "" {
		return errBusy
	}
	e.key = key
	e.faceit.SetKey(key)
	return e.saveConfig()
}

func (e *Engine) begin(kind string) (context.Context, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.busy != "" {
		return nil, errBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.busy, e.cancel, e.message = kind, cancel, ""
	return ctx, nil
}

func (e *Engine) end() {
	e.mu.Lock()
	e.cancel()
	e.mu.Unlock()
	e.markOwned()
	e.mu.Lock()
	e.busy, e.cancel = "", nil
	e.mu.Unlock()
	e.push()
}

// Stop cancels the running job. A half-written demo is removed.
func (e *Engine) Stop() {
	e.mu.Lock()
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
}

func (e *Engine) Busy() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.busy != "" }

// files lists what is in the input folder, without looking inside.
func files(s Settings) ([]string, error) {
	var out []string
	err := filepath.WalkDir(s.In, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == s.In {
				return err
			}
			return nil // an unreadable subfolder shouldn't end the scan
		}
		if d.IsDir() {
			if p != s.In && (!s.Subfolders || d.Name() == doneFolder || strings.EqualFold(p, s.Out)) {
				return fs.SkipDir
			}
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".dem", ".zst", ".gz", ".bz2", ".zip", ".rar", ".7z":
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

var copyRe = regexp.MustCompile(` \(\d+\)`)

// sourceKey identifies a match no matter how often it was downloaded.
func sourceKey(s Source, ref matchRef) string {
	if ref.ID != "" {
		return "faceit:" + ref.ID + "-" + ref.Game + "-" + ref.Part
	}
	n := strings.ToLower(copyRe.ReplaceAllString(s.Name(), ""))
	if i := strings.Index(n, ".dem"); i > 0 {
		n = n[:i]
	}
	return fmt.Sprintf("file:%s:%d", n, s.Size)
}

// Scan fills the list. Nothing on disk changes.
func (e *Engine) Scan() error {
	ctx, err := e.begin("scan")
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.items = nil
	e.mu.Unlock()
	e.push()
	go func() {
		defer e.end()
		list, err := files(e.State().Settings)
		if err != nil {
			e.say("Can't read the folder: %v", err)
			return
		}
		known := map[string]sig{}
		for _, p := range list {
			if s, ok := signature(p); ok {
				known[p] = s
			}
		}
		e.mu.Lock()
		e.known = known
		e.mu.Unlock()
		e.add(ctx, list, true)
	}()
	return nil
}

// add inspects files and appends an item for each demo in them. It returns the
// IDs of items that are ready to run.
func (e *Engine) add(ctx context.Context, paths []string, renames bool) []int {
	e.mu.Lock()
	set, hasKey := e.set, e.key != ""
	e.mu.Unlock()

	ix, err := LoadIndex(set.Out)
	if err != nil {
		e.say("%v", err)
		return nil
	}
	var fresh []*Item
	for _, p := range paths {
		if ctx.Err() != nil {
			return nil
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		for _, f := range Inspect(p, fi) {
			if f.Loose() && !set.Loose {
				continue
			}
			it := &Item{Original: f.Name(), src: f.Source, Size: f.Size, Full: f.Full, Action: actExtract, Status: stReady}
			it.ref = parseFaceit(f.Name())
			if it.ref.ID == "" && f.Entry != "" {
				it.ref = parseFaceit(filepath.Base(p))
				if n := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)); it.ref.ID == "" {
					it.Original = n + "/" + f.Name()
				}
			}
			it.key = sourceKey(f.Source, it.ref)
			if f.Loose() {
				it.Action = actMove
				if rel, err := filepath.Rel(set.Out, p); err == nil {
					if row := ix.ByFile(rel); row != nil {
						continue // one of ours, already named
					}
				}
			}
			it.when = f.Stamp
			if f.Err != nil {
				it.Status, it.Note = stError, f.Err.Error()
			} else if h, err := f.Peek(); err != nil {
				it.Status, it.Note = stError, friendly(err)
			} else {
				it.Map, it.server, it.info = shortMap(h.Map), h.Server, h.InfoOffset
				if f.Loose() && h.InfoOffset >= f.Size {
					it.Status, it.Note = stError, "this demo is cut off, download it again"
				}
			}
			fresh = append(fresh, it)
		}
	}
	if renames && hasKey {
		for _, r := range ix.Rows {
			if r.DateFrom != dateFromFaceit && r.MatchID != "" && ix.exists(r) {
				old := *r
				fresh = append(fresh, &Item{Original: r.File, Action: actRename, Status: stReady, Map: r.Map, Size: r.Bytes, Full: r.Bytes,
					key: r.Key, ref: matchRef{r.MatchID, r.Game, ""}, server: r.Server, when: r.When, old: &old})
			}
		}
	}

	e.mu.Lock()
	fresh = slices.DeleteFunc(fresh, func(it *Item) bool { return e.hidden[hideKey(it)] })
	e.mu.Unlock()
	e.findTwins(fresh, ix)
	// Of two copies, the one that is unpacked already is the quicker to handle.
	slices.SortStableFunc(fresh, func(a, b *Item) int {
		if a.src.Loose() == b.src.Loose() {
			return 0
		}
		if a.src.Loose() {
			return -1
		}
		return 1
	})
	e.lookup(ctx, fresh, hasKey)
	if ctx.Err() != nil {
		return nil
	}

	seen, names := map[string]bool{}, map[string]bool{}
	e.mu.Lock()
	for _, it := range e.items {
		if it.Status == stReady || it.Status == stWorking || it.Status == stDone {
			seen[it.key] = true
			names[strings.ToLower(it.NewName)] = true
		}
	}
	e.mu.Unlock()
	var kept []*Item
	for _, it := range fresh {
		if it.Action == actRename && it.DateFrom != dateFromFaceit {
			continue // still nothing better to call it
		}
		it.Date = it.when.Local().Format("2006-01-02")
		if it.DateFrom == dateFromFaceit {
			it.Date += it.when.Local().Format(" 15:04")
		}
		if it.Status == stReady {
			row := ix.ByKey(it.key)
			switch {
			case it.Action != actRename && row != nil:
				it.Status, it.Note, it.NewName = stSkip, "already extracted", row.File
			case it.Action != actRename && seen[it.key]:
				it.Status, it.Note = stSkip, "second copy of the same demo"
			default:
				seen[it.key] = true
				self := ""
				if it.old != nil {
					self = it.old.File
				}
				it.NewName = freeName(set, it, func(rel string) bool {
					if names[strings.ToLower(rel)] {
						return true
					}
					if strings.EqualFold(rel, self) || strings.EqualFold(filepath.Join(set.Out, filepath.FromSlash(rel)), it.src.Path) {
						return false
					}
					_, err := os.Lstat(filepath.Join(set.Out, filepath.FromSlash(rel)))
					return err == nil
				})
				names[strings.ToLower(it.NewName)] = true
			}
		}
		kept = append(kept, it)
	}
	var ready []int
	e.mu.Lock()
	for _, it := range kept {
		e.nextID++
		it.ID = e.nextID
		e.items = append(e.items, it)
		if it.Status == stReady {
			ready = append(ready, it.ID)
		}
	}
	e.mu.Unlock()
	return ready
}

// lookup fills in match times and teams, four requests at a time.
func (e *Engine) lookup(ctx context.Context, items []*Item, ask bool) {
	var wg sync.WaitGroup
	var once sync.Once
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	parent := ctx
	slots := make(chan struct{}, 4)
	for _, it := range items {
		it.DateFrom = dateFromFile
		if it.ref.ID == "" || it.Status != stReady {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			m, ok := e.faceit.Cached(it.ref.ID)
			if !ok {
				if !ask || parent.Err() != nil {
					return
				}
				var err error
				if m, err = e.faceit.Lookup(parent, it.ref.ID); err != nil {
					if errors.Is(err, errNoMatch) {
						it.Note = "FACEIT doesn't know this match"
					} else if !errors.Is(err, context.Canceled) {
						// A bad key or no connection would fail for every match.
						once.Do(func() {
							e.say("%v, so the remaining dates are download dates. Scan again to retry.", err)
							stop()
						})
					}
					return
				}
			}
			it.when, it.DateFrom, it.Team1, it.Team2 = time.Unix(m.Started, 0), dateFromFaceit, m.Team1, m.Team2
		}()
	}
	wg.Wait()
	e.faceit.Save()
}

// freeName builds the name for an item and adds _2, _3... while it is taken.
func freeName(s Settings, it *Item, taken func(rel string) bool) string {
	base := BuildName(s.Template, NameParts{Map: it.Map, ID: it.ref.Short(), Team1: it.Team1, Team2: it.Team2,
		When: it.when.Local(), Confirmed: it.DateFrom == dateFromFaceit, MarkUnconfirmed: s.MarkDates})
	dir := ""
	if s.ByMap {
		dir = it.Map + "/"
	}
	for n := 1; ; n++ {
		rel := dir + base + ".dem"
		if n > 1 {
			rel = fmt.Sprintf("%s%s_%d.dem", dir, base, n)
		}
		if !taken(rel) {
			return rel
		}
	}
}

// Run processes the chosen items.
func (e *Engine) Run(ids []int) error {
	ctx, err := e.begin("run")
	if err != nil {
		return err
	}
	e.push()
	go func() {
		defer e.end()
		e.run(ctx, ids)
	}()
	return nil
}

func (e *Engine) run(ctx context.Context, ids []int) {
	e.mu.Lock()
	set := e.set
	want := map[int]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var todo []*Item
	for _, it := range e.items {
		if want[it.ID] && it.Status == stReady {
			todo = append(todo, it)
		}
	}
	e.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	if err := os.MkdirAll(set.Out, 0o755); err != nil {
		e.say("Can't create the output folder: %v", err)
		return
	}
	e.outMu.Lock()
	ix, err := LoadIndex(set.Out)
	e.outMu.Unlock()
	if err != nil {
		e.say("%v", err)
		return
	}

	// Left behind if the PC lost power during an earlier run.
	if old, _ := filepath.Glob(filepath.Join(set.Out, ".unpacking-*.tmp")); len(old) > 0 {
		for _, p := range old {
			os.Remove(p)
		}
	}

	jobs := make(chan *Item)
	var wg sync.WaitGroup
	var tally struct {
		sync.Mutex
		ok, bad, gone int
		warn          error
	}
	for range min(2, runtime.NumCPU()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				if it.Action != actRename {
					if _, err := os.Stat(it.src.Path); os.IsNotExist(err) {
						tally.Lock()
						tally.gone++
						tally.Unlock()
						e.drop(func(o *Item) bool { return o == it })
						continue
					}
				}
				e.change(it, func() { it.Status, it.Note, it.Progress = stWorking, "", 0 })
				note, warn, err := e.process(ctx, set, ix, it)
				tally.Lock()
				if err == nil {
					tally.ok++
				} else if ctx.Err() == nil {
					tally.bad++
				}
				if warn != nil {
					tally.warn = warn
				}
				tally.Unlock()
				e.change(it, func() {
					switch {
					case err == nil:
						it.Status, it.Note, it.Progress = stDone, note, 1
					case ctx.Err() != nil:
						it.Status, it.Note, it.Progress = stReady, "", 0
					default:
						it.Status, it.Note, it.Progress = stError, friendly(err), 0
					}
				})
				if err == nil && it.Action == actExtract && set.After != afterKeep {
					if err := e.tidy(ctx, set, it.src); err != nil {
						e.change(it, func() { it.Note = "extracted, but the archive couldn't be moved: " + friendly(err) })
					}
				}
			}
		}()
	}
feed:
	for _, it := range todo {
		select {
		case jobs <- it:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()

	msg := fmt.Sprintf("%s finished", count(tally.ok, "demo"))
	if tally.bad > 0 {
		msg += fmt.Sprintf(", %d failed", tally.bad)
	}
	if tally.gone > 0 {
		msg += fmt.Sprintf(", %d no longer in the folder", tally.gone)
	}
	if ctx.Err() != nil {
		msg = "Stopped. " + msg
	}
	if tally.warn != nil {
		msg += ". " + tally.warn.Error()
	}
	e.say("%s", msg)
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func (e *Engine) change(it *Item, fn func()) {
	e.mu.Lock()
	fn()
	c := *it
	e.mu.Unlock()
	e.emit("item", c)
}

// process handles one item. The demo appears under its final name only after all
// of it was read and checked.
func (e *Engine) process(ctx context.Context, set Settings, ix *Index, it *Item) (note string, warn, err error) {
	row := &Row{Key: it.key, Map: it.Map, When: it.when, DateFrom: it.DateFrom, MatchID: it.ref.ID, Game: it.ref.Game,
		Team1: it.Team1, Team2: it.Team2, Server: it.server, Original: it.Original, Extracted: time.Now()}

	from, infoAt := it.src.Path, it.info
	switch it.Action {
	case actExtract:
		tmp, info, err := e.unpack(ctx, set, it)
		if err != nil {
			return "", nil, err
		}
		from, infoAt = tmp, info
		defer os.Remove(tmp) // no-op after the rename
	case actRename:
		from = filepath.Join(set.Out, filepath.FromSlash(it.old.File))
		row.Original, row.Extracted, row.Minutes = it.old.Original, it.old.Extracted, it.old.Minutes
	}
	fi, err := os.Stat(from)
	if err != nil {
		return "", nil, err
	}
	row.Bytes = fi.Size()
	if it.Action != actRename {
		if f, err := os.Open(from); err == nil {
			row.Minutes = ReadDuration(f, infoAt, fi.Size()) / 60
			f.Close()
		}
		if row.Minutes == 0 {
			note = "the recording wasn't closed properly, it may end early"
		}
	}

	e.outMu.Lock()
	defer e.outMu.Unlock()
	rel := freeName(set, it, func(rel string) bool {
		p := filepath.Join(set.Out, filepath.FromSlash(rel))
		if strings.EqualFold(p, from) {
			return false
		}
		_, err := os.Lstat(p)
		return err == nil
	})
	to := filepath.Join(set.Out, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return "", nil, err
	}
	if err := moveFile(ctx, from, to); err != nil {
		return "", nil, err
	}
	// Sorting by date in Explorer should follow the match, not the unpacking.
	_ = os.Chtimes(to, it.when, it.when)
	row.File = rel
	ix.Put(row)
	e.mu.Lock()
	it.NewName = rel
	e.mu.Unlock()
	if err := ix.Save(); errors.Is(err, errCSVBusy) {
		warn = err
	} else if err != nil {
		return "", nil, fmt.Errorf("the demo is in place, but the index couldn't be saved: %w", err)
	}
	return note, warn, nil
}

// unpack writes the demo to a temporary file in the output folder.
func (e *Engine) unpack(ctx context.Context, set Settings, it *Item) (path string, info int64, err error) {
	if free := freeSpace(set.Out); free > 0 && it.Full > 0 && free < it.Full+64<<20 {
		return "", 0, fmt.Errorf("not enough disk space: this demo needs %.1f GB", float64(it.Full)/1e9)
	}
	st, err := it.src.Open()
	if err != nil {
		return "", 0, err
	}
	defer st.Close()
	f, err := os.CreateTemp(set.Out, ".unpacking-*.tmp")
	if err != nil {
		return "", 0, err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(f.Name())
			path = ""
		}
	}()
	buf := make([]byte, 1<<20)
	var size int64
	last := time.Now()
	for {
		if ctx.Err() != nil {
			return f.Name(), 0, ctx.Err()
		}
		n, rerr := st.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return f.Name(), 0, err
			}
			size += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return f.Name(), 0, rerr
		}
		if time.Since(last) > 200*time.Millisecond {
			last = time.Now()
			p := st.Fraction()
			e.change(it, func() { it.Progress = p })
		}
	}
	h, err := ReadHeader(io.NewSectionReader(f, 0, size))
	if err != nil {
		return f.Name(), 0, err
	}
	if h.InfoOffset >= size {
		return f.Name(), 0, errCut
	}
	return f.Name(), h.InfoOffset, nil
}

var errCut = errors.New("this demo is cut off, download it again")

// tidy moves an archive out of the way once every demo in it is dealt with.
func (e *Engine) tidy(ctx context.Context, set Settings, src Source) error {
	p := src.Path
	e.outMu.Lock()
	defer e.outMu.Unlock()
	e.mu.Lock()
	open := false
	for _, o := range e.items {
		open = open || o.src.Path == p && o.Status != stDone && o.Status != stSkip
	}
	e.mu.Unlock()
	if _, err := os.Stat(p); open || os.IsNotExist(err) {
		return nil
	}
	if set.After == afterRecycle {
		if src.Mixed {
			return nil // the zip holds other things too
		}
		return e.recycle([]string{p})
	}
	dir := filepath.Join(filepath.Dir(p), doneFolder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	ext := filepath.Ext(p)
	stem := strings.TrimSuffix(filepath.Base(p), ext)
	to := filepath.Join(dir, stem+ext)
	for n := 2; ; n++ {
		if _, err := os.Lstat(to); os.IsNotExist(err) {
			break
		}
		to = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, n, ext))
	}
	return moveFile(ctx, p, to)
}

// moveFile renames, or copies and then removes when the target is another drive.
func moveFile(ctx context.Context, from, to string) error {
	if from == to {
		return nil
	}
	err := os.Rename(from, to)
	if err == nil || !crossDevice(err) {
		return err
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), ".moving-*.tmp")
	if err != nil {
		return err
	}
	_, err = io.Copy(out, ctxReader{ctx, in})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(out.Name(), to)
	}
	if err != nil {
		os.Remove(out.Name())
		return err
	}
	in.Close()
	return os.Remove(from)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func friendly(err error) string {
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "this archive is cut off, download it again"
	case errors.Is(err, os.ErrPermission):
		return "Windows wouldn't allow it, the file may be open in another program"
	case errors.Is(err, os.ErrNotExist):
		return "the file is gone, scan again"
	case diskFull(err):
		return "the disk is full"
	}
	var pe *os.PathError
	var no syscall.Errno
	if errors.As(err, &pe) || errors.As(err, &no) {
		return err.Error()
	}
	for _, known := range []error{errNotDemo, errCSGO, errBadStart, errCut} {
		if errors.Is(err, known) {
			return err.Error()
		}
	}
	if s := err.Error(); strings.HasPrefix(s, "this ") || strings.HasPrefix(s, "not enough") || strings.HasPrefix(s, "the demo") {
		return s
	}
	return "this archive is damaged, download it again (" + err.Error() + ")"
}

const watchEvery = 3 * time.Second

type sig struct {
	size int64
	mod  time.Time
}

func signature(p string) (sig, bool) {
	fi, err := os.Stat(p)
	if err != nil || fi.Size() == 0 {
		return sig{}, false
	}
	return sig{fi.Size(), fi.ModTime()}, true
}
