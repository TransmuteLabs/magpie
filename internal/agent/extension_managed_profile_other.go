//go:build !unix

package agent

import "io/fs"

func privateProfileEntry(fs.FileInfo, bool) bool {
	return false
}
