//go:build !linux && !darwin

package cli

import "os"

var platformWorkspaceOwnerUID func(info os.FileInfo) (int, bool)
