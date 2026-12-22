//go:build !windows

package plan

import "os"

func readShared(path string) ([]byte, error) { return os.ReadFile(path) }
