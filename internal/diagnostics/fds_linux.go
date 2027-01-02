//go:build linux

package diagnostics

import "os"

func openFDCount() *int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return nil
	}
	n := len(entries)
	return &n
}
