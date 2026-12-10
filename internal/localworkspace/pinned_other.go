//go:build !linux

package localworkspace

const flagNoFollow = 0

const flagNonBlock = 0

const flagDirectory = 0

const platformSupportsSecureCreate = false

const platformSupportsPinnedSnapshot = false

var platformPinnedBackendImpl pinnedBackend
