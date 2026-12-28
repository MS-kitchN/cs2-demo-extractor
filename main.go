// CS2 Demo Extractor unpacks a folder of FACEIT demos and names each one after
// its map and match date.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const appName = "CS2 Demo Extractor"

var version = "1.3.0"

type instance struct {
	Host  string `json:"host"`
	Token string `json:"token"`
}

func (i instance) url() string { return "http://" + i.Host + "/?t=" + i.Token }

func (i instance) alive() bool {
	c := http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(i.url())
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusSeeOther
}

func main() {
	stay := flag.Bool("stay", false, "keep running without a window, and print the address (for development)")
	data := flag.String("data", "", "folder for settings (for development)")
	resume := flag.Bool("resume", false, "take over the window of the copy that is being updated")
	show := flag.Bool("version", false, "print the version and quit")
	flag.Parse()
	if *show {
		fmt.Println(version)
		return
	}
	if err := run(*stay, *resume, *data); err != nil {
		alert(fmt.Sprintf("%s couldn't start: %v", appName, err))
		os.Exit(1)
	}
}

func run(stay, resume bool, dir string) error {
	args := []string{"-resume"}
	if stay {
		args = append(args, "-stay")
	}
	if dir != "" {
		args = append(args, "-data", dir)
	}
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(base, "cs2-demo-extractor")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// A second launch shows the window of the copy that is already running.
	lock := filepath.Join(dir, "instance.json")
	var other instance
	if b, err := os.ReadFile(lock); err == nil && json.Unmarshal(b, &other) == nil && other.Host != "" && !resume && other.alive() {
		return openWindow(other.url())
	}

	exe, _ := os.Executable()
	if exe, err := filepath.EvalSymlinks(exe); err == nil {
		go forgetOld(exe)
	}

	var ln net.Listener
	var err error
	me := other
	if resume && strings.HasPrefix(other.Host, "127.0.0.1:") && other.Token != "" {
		// Same address and token, so the open window reconnects by itself.
		for range 50 {
			if ln, err = net.Listen("tcp", other.Host); err == nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if ln == nil {
		resume = false
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
		raw := make([]byte, 24)
		rand.Read(raw)
		me = instance{ln.Addr().String(), hex.EncodeToString(raw)}
		b, _ := json.Marshal(me)
		if err := writeFile(lock, b); err != nil {
			return err
		}
	}
	keepLock := false
	defer func() {
		if !keepLock {
			os.Remove(lock)
		}
	}()

	hub := &Hub{clients: map[chan []byte]bool{}, changed: time.Now()}
	eng := NewEngine(dir, hub.Emit)
	srv := &http.Server{Handler: Handler(eng, hub, me.Token, me.Host), ReadHeaderTimeout: 10 * time.Second}
	fail := make(chan error, 1)
	go func() { fail <- srv.Serve(ln) }()
	_ = eng.Scan()
	go eng.Follow(watchEvery, nil)
	if eng.State().Settings.Updates {
		go eng.update.Check(context.Background())
	}

	if stay {
		fmt.Println(me.url())
	} else if !resume {
		if err := openWindow(me.url()); err != nil {
			return fmt.Errorf("no browser could be opened: %w", err)
		}
	}
	// Closing the window ends the app, once running extractions are finished.
	began, seen := time.Now(), false
	for {
		select {
		case err := <-fail:
			return err
		case exe := <-eng.update.restart:
			keepLock = true
			srv.Close()
			return handOver(exe, args, me)
		case <-time.After(time.Second):
		}
		if stay {
			continue
		}
		alone := hub.Alone()
		seen = seen || alone == 0
		if (seen && alone > 6*time.Second) || (!seen && time.Since(began) > 2*time.Minute) {
			if !eng.Busy() {
				return nil
			}
		}
	}
}

// handOver starts the new version and waits until it answers. If it doesn't, the
// old version is put back and started again.
func handOver(exe string, args []string, me instance) error {
	start := func() (*exec.Cmd, bool) {
		c := exec.Command(exe, args...)
		c.Stdout = os.Stdout
		if c.Start() != nil {
			return nil, false
		}
		ended := make(chan struct{})
		go func() { c.Wait(); close(ended) }()
		for limit := time.Now().Add(20 * time.Second); time.Now().Before(limit); {
			select {
			case <-ended: // crashed, no need to wait any longer
				return nil, false
			case <-time.After(300 * time.Millisecond):
			}
			if me.alive() {
				return c, true
			}
		}
		return c, false
	}
	c, ok := start()
	if ok {
		return nil
	}
	if c != nil {
		c.Process.Kill()
		time.Sleep(500 * time.Millisecond) // until Windows lets go of the file
	}
	if err := unswap(exe); err != nil {
		return fmt.Errorf("the new version doesn't start: %w", err)
	}
	if _, ok := start(); !ok {
		return fmt.Errorf("the app didn't restart after a failed update, start it again")
	}
	return nil
}
