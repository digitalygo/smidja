package cli

import "os"

func workspaceOwnedByCurrentUser(info os.FileInfo) bool {
	if info == nil || platformWorkspaceOwnerUID == nil {
		return false
	}
	uid, ok := platformWorkspaceOwnerUID(info)
	return ok && uid == os.Getuid()
}
