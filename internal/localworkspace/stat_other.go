//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly && !solaris

package localworkspace

import "os"

var platformFileIdentity func(info os.FileInfo) string

var platformLinkCount func(info os.FileInfo) (uint64, bool)
