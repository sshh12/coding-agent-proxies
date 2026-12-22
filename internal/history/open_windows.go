//go:build windows

package history

import (
	"os"
	"runtime"
	"syscall"
)

// open reads a file without getting in the way of the program that owns it: it can still be
// written, renamed or deleted. Only replacing it with another file has to wait.
func open(path string) (*os.File, error) {
	if len(path) > 240 {
		path = `\\?\` + path
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	const sequential = 0x08000000
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, sequential, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// background lets everything else go first on the CPU. Windows' own background mode would
// also slow the disk down to a crawl. The goroutine's thread ends with it.
func background() {
	runtime.LockOSThread()
	const currentThread, lowest = ^uintptr(1), ^uintptr(1) // both are -2
	_, _, _ = syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadPriority").Call(currentThread, lowest)
}
