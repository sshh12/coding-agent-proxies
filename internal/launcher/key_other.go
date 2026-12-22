//go:build !windows

package launcher

import (
	"bufio"
	"os"
)

// readKey reads the first character of a line.
func readKey() byte {
	s, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if s == "" {
		return 0
	}
	return s[0]
}
