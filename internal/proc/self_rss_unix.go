//go:build !windows && (!darwin || !cgo)

package proc

import (
	"context"
	"os"
	"strconv"
	"time"
)

// SelfRSS returns this process's resident memory in bytes.
func SelfRSS() (int64, bool) {
	pid := os.Getpid()
	if data, err := os.ReadFile("/proc/self/stat"); err == nil {
		if row, ok := parseStat(data, int64(os.Getpagesize())); ok && row.pid == pid && row.bytes > 0 {
			return row.bytes, true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "pid=,ppid=,rss=").Output()
	if err != nil {
		return 0, false
	}
	for _, row := range parseResidents(string(out)) {
		if row.pid == pid && row.bytes > 0 {
			return row.bytes, true
		}
	}
	return 0, false
}
