package launcher

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	setConsoleMode    = kernel32.NewProc("SetConsoleMode")
	flushConsoleInput = kernel32.NewProc("FlushConsoleInputBuffer")
	readConsole       = kernel32.NewProc("ReadConsoleW")
)

// readKey waits for one key press on the console, without Enter.
func readKey() byte {
	h := syscall.Handle(os.Stdin.Fd())
	var mode uint32
	if syscall.GetConsoleMode(h, &mode) != nil {
		return 0
	}
	_, _, _ = flushConsoleInput.Call(uintptr(h))
	// Mode 0: no line editing, no echo, and Ctrl+C arrives as a key (which means "no").
	_, _, _ = setConsoleMode.Call(uintptr(h), 0)
	defer setConsoleMode.Call(uintptr(h), uintptr(mode))
	var c uint16
	var n uint32
	r, _, _ := readConsole.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), 1, uintptr(unsafe.Pointer(&n)), 0)
	if r == 0 || n == 0 || c > 127 {
		return 0
	}
	return byte(c)
}
