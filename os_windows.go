package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
)

// downloadsDir asks Windows, because the Downloads folder can be moved.
func downloadsDir() string {
	id := syscall.GUID{Data1: 0x374DE290, Data2: 0x123F, Data3: 0x4565, Data4: [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}}
	var p *uint16
	r, _, _ := shell32.NewProc("SHGetKnownFolderPath").Call(uintptr(unsafe.Pointer(&id)), 0, 0, uintptr(unsafe.Pointer(&p)))
	if p != nil {
		defer ole32.NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(p)))
	}
	if r == 0 && p != nil {
		if s := syscall.UTF16ToString(unsafe.Slice(p, 32<<10)[:wlen(p)]); s != "" {
			return s
		}
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Downloads")
}

func wlen(p *uint16) int {
	n := 0
	for ; n < 32<<10; n++ {
		if *(*uint16)(unsafe.Add(unsafe.Pointer(p), n*2)) == 0 {
			break
		}
	}
	return n
}

// freeSpace returns the free bytes on the drive holding p, or 0 if unknown.
func freeSpace(p string) int64 {
	for {
		if _, err := os.Stat(p); err == nil {
			break
		}
		up := filepath.Dir(p)
		if up == p {
			return 0
		}
		p = up
	}
	u, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return 0
	}
	var free uint64
	r, _, _ := kernel32.NewProc("GetDiskFreeSpaceExW").Call(uintptr(unsafe.Pointer(u)), uintptr(unsafe.Pointer(&free)), 0, 0)
	if r == 0 {
		return 0
	}
	return int64(free)
}

func roots() []string {
	mask, _, _ := kernel32.NewProc("GetLogicalDrives").Call()
	var out []string
	for i := range 26 {
		if mask&(1<<i) != 0 {
			out = append(out, string(rune('A'+i))+`:\`)
		}
	}
	return out
}

func crossDevice(err error) bool {
	return errors.Is(err, syscall.Errno(17)) // ERROR_NOT_SAME_DEVICE
}

func diskFull(err error) bool {
	return errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39))
}

// openWindow shows the app in an Edge or Chrome window without tabs, or in the
// default browser when neither is installed.
func openWindow(url string) error {
	for _, v := range []string{"ProgramFiles(x86)", "ProgramFiles", "LocalAppData"} {
		for _, exe := range []string{`Microsoft\Edge\Application\msedge.exe`, `Google\Chrome\Application\chrome.exe`} {
			base := os.Getenv(v)
			if base == "" {
				continue
			}
			p := filepath.Join(base, exe)
			if _, err := os.Stat(p); err == nil {
				if exec.Command(p, "--app="+url, "--window-size=1180,860").Start() == nil {
					return nil
				}
			}
		}
	}
	return openLink(url)
}

// openLink uses the default browser, where the person is signed in to FACEIT.
func openLink(url string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func openFolder(p string) error { return exec.Command("explorer", p).Start() }

func alert(msg string) {
	t, _ := syscall.UTF16PtrFromString(appName)
	m, _ := syscall.UTF16PtrFromString(msg)
	user32.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
}

// SHFILEOPSTRUCTW as laid out on 64-bit Windows.
type shFileOp struct {
	hwnd     uintptr
	function uint32
	from, to *uint16
	flags    uint16
	aborted  int32
	mappings uintptr
	title    *uint16
}

// recycle sends files to the Recycle Bin. When a drive has none, Windows asks
// before deleting anything for good.
func recycle(paths []string) error {
	var list []uint16 // each path ends with a zero, the list with one more
	for _, p := range paths {
		u, err := syscall.UTF16FromString(p)
		if err != nil {
			return err
		}
		list = append(list, u...)
	}
	list = append(list, 0)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := ole32.NewProc("CoInitializeEx").Call(0, 2); int32(r) >= 0 {
		defer ole32.NewProc("CoUninitialize").Call()
	}
	op := shFileOp{function: 3, from: &list[0], flags: 0x4 | 0x10 | 0x40 | 0x400 | 0x4000} // delete; silent, no confirmation, allow undo, no error box, warn before a real delete
	r, _, _ := shell32.NewProc("SHFileOperationW").Call(uintptr(unsafe.Pointer(&op)))
	runtime.KeepAlive(list)
	if r != 0 || op.aborted != 0 {
		return errors.New("Windows couldn't move everything to the Recycle Bin, some files may be open in another program")
	}
	return nil
}
