package localworkspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var errOutsideWorkspace = errors.New("path is outside the local workspace")

var errProtectedPath = errors.New("path is protected")

var errSymlinkPath = errors.New("path contains a symbolic link")

var errInvalidPath = errors.New("invalid path")

var errHardLinkPath = errors.New("path is a hard link")

var errPathChanged = errors.New("path changed during access")

var errNotDirectory = errors.New("path is not a directory")

var errNotRegular = errors.New("path is not a regular file")

var errTooLarge = errors.New("file exceeds size limit")

var errUnsupportedFile = errors.New("file is not UTF-8 text")

var errRepositoryNotApproved = errors.New("repository configuration is not approved")

var errRepositoryFileNotApproved = errors.New("repository file is not approved")

var errInvalidRepositoryFile = errors.New("invalid repository file")

var errUnsupportedPlatform = errors.New("operation requires Linux secure file descriptors and is not supported on this platform")

var errWorkspaceClosed = errors.New("local workspace is closed")

func isProtectedComponent(component string) bool {
	if component == "" || component == "." {
		return false
	}
	if strings.HasPrefix(component, ".") {
		return true
	}
	lower := strings.ToLower(component)
	switch lower {
	case "credentials", "secrets", "keys", "keystore", "passwd", "shadow":
		return true
	}
	if strings.Contains(lower, "credential") {
		return true
	}
	if strings.Contains(lower, "secret") {
		return true
	}
	if strings.Contains(lower, "service-account") || strings.Contains(lower, "service_account") {
		return true
	}
	for _, prefix := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".env"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func isProtectedRel(rel string) bool {
	if rel == "." || rel == "" {
		return false
	}
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if isProtectedComponent(component) {
			return true
		}
	}
	return false
}

func isProtectedRepoPath(repoPath string) bool {
	if repoPath == "." || repoPath == "" {
		return false
	}
	parts := strings.FieldsFunc(repoPath, func(value rune) bool {
		return value == '/' || value == rune(filepath.Separator)
	})
	for _, component := range parts {
		if isProtectedComponent(component) {
			return true
		}
	}
	return false
}

func (w *Workspace) validateLexicalRel(rel string) error {
	if rel == "." {
		return nil
	}
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if component == ".." {
			return errOutsideWorkspace
		}
		if component == "" || component == "." {
			return errInvalidPath
		}
		if isProtectedComponent(component) {
			return errProtectedPath
		}
	}
	return nil
}

func (w *Workspace) resolveRel(value string) (string, error) {
	if strings.ContainsRune(value, '\x00') {
		return "", errInvalidPath
	}
	if value == "" {
		return ".", nil
	}
	if filepath.IsAbs(value) {
		cleaned := filepath.Clean(value)
		for _, base := range []string{w.root, w.inputRoot} {
			if cleaned == base {
				return ".", nil
			}
			prefix := base + string(filepath.Separator)
			if strings.HasPrefix(cleaned, prefix) {
				rel := cleaned[len(prefix):]
				if err := w.validateLexicalRel(rel); err != nil {
					return "", err
				}
				return rel, nil
			}
		}
		return "", errOutsideWorkspace
	}
	rel := filepath.Clean(value)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errOutsideWorkspace
	}
	if err := w.validateLexicalRel(rel); err != nil {
		return "", err
	}
	return rel, nil
}

func (w *Workspace) ResolveRel(value string) (string, error) {
	if w.isClosed() {
		return "", errWorkspaceClosed
	}
	return w.resolveRel(value)
}

func (w *Workspace) Confine(value string) (string, error) {
	if w.isClosed() {
		return "", errWorkspaceClosed
	}
	rel, err := w.resolveRel(value)
	if err != nil {
		return "", err
	}
	if rel == "." {
		return w.root, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	prefix := ""
	for index, part := range parts {
		prefix = joinRel(prefix, part)
		info, err := w.pinned.lstat(prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errSymlinkPath
		}
		if index < len(parts)-1 && !info.IsDir() {
			return "", errNotDirectory
		}
	}
	return w.absPath(rel), nil
}

func ValidateRepoFile(value string) error {
	if value == "" {
		return nil
	}
	if strings.ContainsRune(value, '\x00') {
		return errInvalidRepositoryFile
	}
	cleaned := filepath.Clean(value)
	if filepath.IsAbs(cleaned) || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return errInvalidRepositoryFile
	}
	return nil
}

type gitConfigInfo struct {
	FormatVersion string
	ObjectFormat  string
}

func ScanGitConfig(data []byte) error {
	_, err := scanGitConfigData(data)
	return err
}

func scanGitConfigData(data []byte) (gitConfigInfo, error) {
	var info gitConfigInfo
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			end := strings.Index(trimmed, "]")
			if end < 0 {
				return info, errRepositoryNotApproved
			}
			inside := strings.TrimSpace(trimmed[1:end])
			if split := strings.IndexAny(inside, " \t\""); split >= 0 {
				inside = inside[:split]
			}
			section = strings.ToLower(strings.TrimSpace(inside))
			continue
		}
		keyPart := trimmed
		valuePart := ""
		if at := strings.Index(keyPart, "="); at >= 0 {
			valuePart = strings.TrimSpace(keyPart[at+1:])
			keyPart = keyPart[:at]
		}
		key := strings.ToLower(strings.TrimSpace(keyPart))
		if section == "core" && key == "repositoryformatversion" {
			info.FormatVersion = gitConfigValue(valuePart)
		}
		if section == "extensions" && key == "objectformat" {
			info.ObjectFormat = gitConfigValue(valuePart)
		}
		switch {
		case section == "pager" || section == "include" || strings.HasPrefix(section, "includeif"):
			return info, errRepositoryNotApproved
		case section == "filter" || section == "difftool" || section == "mergetool" || section == "credential":
			return info, errRepositoryNotApproved
		case (strings.HasPrefix(section, "gpg") || section == "signing") && key == "program":
			return info, errRepositoryNotApproved
		case section == "diff" && (key == "external" || key == "command" || key == "textconv"):
			return info, errRepositoryNotApproved
		case section == "merge" && key == "driver":
			return info, errRepositoryNotApproved
		case section == "core" && (key == "pager" || key == "hookspath" || key == "attributesfile" || key == "alternaterefscommand" || key == "sshcommand" || key == "editor" || key == "askpass" || key == "gitproxy" || strings.HasPrefix(key, "fsmonitor")):
			return info, errRepositoryNotApproved
		case section == "extensions" && key != "" && key != "objectformat":
			return info, errRepositoryNotApproved
		}
	}
	return info, nil
}

func gitConfigValue(value string) string {
	value = strings.TrimSpace(value)
	if comment := strings.IndexAny(value, ";#"); comment >= 0 {
		value = strings.TrimSpace(value[:comment])
	}
	if fields := strings.Fields(value); len(fields) > 0 {
		return strings.Trim(fields[0], "\"")
	}
	return ""
}
