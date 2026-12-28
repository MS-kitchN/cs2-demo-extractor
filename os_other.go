//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

func downloadsDir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Downloads")
}

func freeSpace(p string) int64 {
	for {
		var s syscall.Statfs_t
		if syscall.Statfs(p, &s) == nil {
			return int64(s.Bavail) * int64(s.Bsize)
		}
		up := filepath.Dir(p)
		if up == p {
			return 0
		}
		p = up
	}
}

func roots() []string { return []string{"/"} }

func crossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
func diskFull(err error) bool    { return errors.Is(err, syscall.ENOSPC) }

func openWindow(url string) error { return opener(url) }
func openLink(url string) error   { return opener(url) }
func openFolder(p string) error   { return opener(p) }

func opener(s string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", s).Start()
	}
	return exec.Command("xdg-open", s).Start()
}

func alert(msg string) { fmt.Fprintln(os.Stderr, msg) }

func recycle(paths []string) error {
	return exec.Command("gio", append([]string{"trash", "--"}, paths...)...).Run()
}
