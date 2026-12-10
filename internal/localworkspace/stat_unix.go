//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris

package localworkspace

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

var platformFileIdentity = func(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return ""
	}
	return fmt.Sprintf("%v:%v", stat.Dev, stat.Ino)
}

var platformLinkCount = func(info os.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, false
	}
	count, err := strconv.ParseUint(fmt.Sprint(stat.Nlink), 10, 64)
	if err != nil {
		return 0, false
	}
	return count, true
}
