//go:build unix

package agent

import (
	"io/fs"
	"os"
	"syscall"
)

func privateProfileEntry(info fs.FileInfo, singleLink bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && (!singleLink || stat.Nlink == 1)
}
