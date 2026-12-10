//go:build linux || darwin

package cli

import (
	"os"
	"syscall"
)

var platformWorkspaceOwnerUID = func(info os.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, false
	}
	return int(stat.Uid), true
}
