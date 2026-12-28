package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// This file keeps the list short and true to what is in the folder.

// SetAuto turns automatic extraction of new downloads on or off, for good.
func (e *Engine) SetAuto(on bool) error {
	e.mu.Lock()
	e.watching, e.set.Auto = on, on
	err := e.saveConfig()
	e.mu.Unlock()
	e.push()
	return err
}

// watchNow turns it on until the app is closed.
func (e *Engine) watchNow() {
	e.mu.Lock()
	e.watching = true
	e.mu.Unlock()
}

// Follow keeps the list in step with the folder until stop is closed: files that
// were deleted or moved away leave the list, new ones join it.
func (e *Engine) Follow(every time.Duration, stop <-chan struct{}) {
	pending := map[string]sig{}
	t := time.NewTicker(every)
	defer t.Stop()
	for n := 0; ; n++ {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		e.mu.Lock()
		set, busy, auto := e.set, e.busy != "", e.watching
		e.mu.Unlock()
		if busy || set.Subfolders && n%4 != 0 { // a whole folder tree takes longer to read
			continue
		}
		list, err := files(set)
		if err != nil {
			continue // for example a USB drive that was unplugged
		}
		if e.drop(func(it *Item) bool {
			if it.Status == stDone || it.Status == stWorking {
				return false
			}
			p := it.src.Path
			if it.Action == actRename {
				p = filepath.Join(set.Out, filepath.FromSlash(it.old.File))
			}
			_, err := os.Stat(p)
			return os.IsNotExist(err)
		}) {
			e.markOwned()
			e.push()
		}

		var ripe []string
		seen := map[string]bool{}
		for _, p := range list {
			s, ok := signature(p)
			if !ok {
				continue
			}
			seen[p] = true
			e.mu.Lock()
			old := e.known[p] == s
			e.mu.Unlock()
			if old {
				continue
			}
			if pending[p] == s { // unchanged since the last look: the download is finished
				ripe = append(ripe, p)
			} else {
				pending[p] = s
			}
		}
		for p := range pending {
			if !seen[p] {
				delete(pending, p)
			}
		}
		if len(ripe) == 0 {
			continue
		}
		kind := "scan"
		if auto {
			kind = "run"
		}
		ctx, err := e.begin(kind)
		if err != nil {
			continue // busy after all, try on the next tick
		}
		e.mu.Lock()
		for _, p := range ripe {
			e.known[p] = pending[p]
			delete(pending, p)
		}
		e.mu.Unlock()
		e.drop(func(it *Item) bool { return it.Status != stDone && slices.Contains(ripe, it.src.Path) })
		ids := e.add(ctx, ripe, false)
		e.push()
		if auto && len(ids) > 0 {
			e.run(ctx, ids)
		}
		e.end()
	}
}

// drop removes items from the list. Files on disk aren't touched.
func (e *Engine) drop(which func(*Item) bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(e.items)
	e.items = slices.DeleteFunc(e.items, which)
	return len(e.items) != n
}

// hideKey names one demo in one file. A file that is downloaded again is a new one.
func hideKey(it *Item) string {
	if it.Action == actRename {
		return "rename|" + it.old.File
	}
	return fmt.Sprintf("%s|%s|%d|%d", it.src.Path, it.src.Entry, it.src.Size, it.src.Stamp.Unix())
}

// Hide takes demos off the list for good. Files on disk aren't touched.
func (e *Engine) Hide(ids []int) error {
	e.mu.Lock()
	e.items = slices.DeleteFunc(e.items, func(it *Item) bool {
		if it.Status == stWorking || !slices.Contains(ids, it.ID) {
			return false
		}
		if it.Status != stDone || it.Action == actExtract { // a moved demo is no longer there to hide
			e.hidden[hideKey(it)] = true
		}
		return true
	})
	err := e.saveConfig()
	e.mu.Unlock()
	e.markOwned()
	e.push()
	return err
}

// Unhide brings all hidden demos back.
func (e *Engine) Unhide() error {
	if e.Busy() {
		return errBusy
	}
	e.mu.Lock()
	e.hidden = map[string]bool{}
	err := e.saveConfig()
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return e.Scan()
}

// findTwins recognises a demo without a match ID in its name, such as
// "nuke1.dem", when the same demo is also there with its ID. It then gets the
// match date and teams, and isn't extracted twice. Same map, same server, same
// size to the byte and same position of the closing block means same recording.
func (e *Engine) findTwins(fresh []*Item, ix *Index) {
	type mark struct {
		m, server  string
		full, info int64
	}
	of := func(it *Item) mark { return mark{it.Map, it.server, it.Full, it.info} }
	named := map[mark]*Item{}
	note := func(it *Item) {
		if it.ref.ID != "" && it.Full > 0 && it.info > 0 && it.Status != stError {
			named[of(it)] = it
		}
	}
	e.mu.Lock()
	for _, it := range e.items {
		note(it)
	}
	e.mu.Unlock()
	for _, it := range fresh {
		note(it)
	}
	for _, it := range fresh {
		if it.ref.ID != "" || it.Full == 0 || it.info == 0 || it.Status != stReady {
			continue
		}
		if t := named[of(it)]; t != nil {
			it.ref, it.key = t.ref, t.key
			continue
		}
		for _, r := range ix.Rows {
			if r.MatchID == "" || r.Bytes != it.Full || r.Map != it.Map || r.Server != it.server || !ix.exists(r) {
				continue
			}
			if h, err := (Source{Path: ix.path(r), Size: r.Bytes}).Peek(); err == nil && h.InfoOffset == it.info {
				it.ref, it.key = matchRef{ID: r.MatchID, Game: r.Game}, r.Key
				break
			}
		}
	}
}

// leftover is a download that isn't needed any more, because every demo in it is
// in the output folder.
type leftover struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	path string
}

func (e *Engine) findLeftovers(ix *Index) []leftover {
	e.mu.Lock()
	defer e.mu.Unlock()
	keep, seen := map[string]bool{}, map[string]bool{}
	var order []string
	for _, it := range e.items {
		p := it.src.Path
		if p == "" {
			continue
		}
		if !seen[p] {
			seen[p] = true
			order = append(order, p)
		}
		row := ix.ByKey(it.key)
		if it.src.Mixed || it.Status != stDone && it.Status != stSkip || row == nil || strings.EqualFold(ix.path(row), p) {
			keep[p] = true
		}
	}
	var out []leftover
	for _, p := range order {
		if keep[p] {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			out = append(out, leftover{filepath.Base(p), fi.Size(), p})
		}
	}
	return out
}

// Clean sends leftovers to the Recycle Bin.
func (e *Engine) Clean() (int, error) {
	if _, err := e.begin("clean"); err != nil {
		return 0, err
	}
	defer e.end()
	e.markOwned() // look again, a demo may have been deleted since
	e.mu.Lock()
	var paths []string
	for _, l := range e.leftover {
		paths = append(paths, l.path)
	}
	e.mu.Unlock()
	if len(paths) == 0 {
		return 0, errors.New("there is nothing left to clean up")
	}
	err := e.recycle(paths)
	n := 0
	for _, p := range paths {
		if _, serr := os.Stat(p); os.IsNotExist(serr) {
			n++
		}
	}
	e.drop(func(it *Item) bool {
		if it.src.Path == "" || it.Status == stDone {
			return false
		}
		_, serr := os.Stat(it.src.Path)
		return os.IsNotExist(serr)
	})
	e.say("%s moved to the Recycle Bin", count(n, "download"))
	if err == nil && n < len(paths) {
		err = errors.New("some files couldn't be moved, they may be open in another program")
	}
	return n, err
}
