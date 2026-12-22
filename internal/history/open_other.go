//go:build !windows

package history

import "os"

func open(path string) (*os.File, error) { return os.Open(path) }

func background() {}
