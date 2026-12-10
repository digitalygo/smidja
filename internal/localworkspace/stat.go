package localworkspace

import "os"

func identityOf(info os.FileInfo) string {
	if info == nil || platformFileIdentity == nil {
		return ""
	}
	return platformFileIdentity(info)
}

func linkCountOf(info os.FileInfo) (uint64, bool) {
	if info == nil || platformLinkCount == nil {
		return 0, false
	}
	return platformLinkCount(info)
}

func hasHardLink(info os.FileInfo) bool {
	count, known := linkCountOf(info)
	return !known || count > 1
}
