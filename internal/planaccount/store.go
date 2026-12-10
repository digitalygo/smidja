package planaccount

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	stateVersion    = 1
	stateFileName   = "account.json"
	lockFileName    = "account.json.lock"
	maxStateBytes   = 1 << 20
	maxTokenBytes   = 16 << 10
	maxIDTokenBytes = 64 << 10
)

var (
	uuidHostIDPattern       = regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	thumbprintHostIDPattern = regexp.MustCompile(`^urn:ietf:params:oauth:jwk-thumbprint:[A-Za-z0-9_-]{8,256}$`)
	didKeyHostIDPattern     = regexp.MustCompile(`^did:key:[A-Za-z0-9._:%-]{8,512}$`)
)

func validHostID(value string) bool {
	return uuidHostIDPattern.MatchString(value) || thumbprintHostIDPattern.MatchString(value) || didKeyHostIDPattern.MatchString(value)
}

func generateHostID(randomBytes func([]byte) (int, error)) (string, error) {
	var raw [16]byte
	if _, err := randomBytes(raw[:]); err != nil {
		return "", err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return "urn:uuid:" + formatUUID(raw), nil
}

func formatUUID(raw [16]byte) string {
	const hexDigits = "0123456789abcdef"
	var out strings.Builder
	out.Grow(36)
	for i, b := range raw {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			out.WriteByte('-')
		}
		out.WriteByte(hexDigits[b>>4])
		out.WriteByte(hexDigits[b&0x0f])
	}
	return out.String()
}

func cleanStateDir(dir string) (string, Code) {
	if strings.TrimSpace(dir) == "" {
		return "", CodeInvalidArgument
	}
	cleaned := filepath.Clean(dir)
	if cleaned == "." || cleaned == string(filepath.Separator) {
		return "", CodeInvalidArgument
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.Clean(home) == cleaned {
		return "", CodeInvalidArgument
	}
	return cleaned, ""
}

func ensurePrivateDir(dir string) Code {
	info, err := os.Lstat(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return CodeStateInsecure
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return CodeStateInsecure
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return CodeStateInsecure
		}
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return CodeStateInsecure
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return CodeStateInsecure
		}
		info, err = os.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return CodeStateInsecure
		}
	}
	return ""
}

func verifyPrivateDir(dir string) Code {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return CodeStateInsecure
	}
	if info.Mode().Perm()&0o077 != 0 {
		return CodeStateInsecure
	}
	return ""
}

func validClientID(value string) bool {
	if value == "" || len(value) > 256 || value == dynamicClientID {
		return false
	}
	if strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r <= 32 || r == 127 {
			return false
		}
	}
	return true
}

func validBoundText(value string, maxLen int) bool {
	return strings.TrimSpace(value) == value && value != "" && len(value) <= maxLen
}

func storedEmail(value string) string {
	value = strings.TrimSpace(value)
	if !validEmail(value) {
		return ""
	}
	return value
}

func validEmail(value string) bool {
	if len(value) > 254 || strings.TrimSpace(value) != value {
		return false
	}
	if value == "" {
		return true
	}
	if !strings.Contains(value, "@") || strings.ContainsAny(value, " <>") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validatePersistedState(state persistedState) Code {
	if state.Version != stateVersion || !validHostID(state.HostID) {
		return CodeStateCorrupt
	}
	if state.Registration != nil {
		reg := state.Registration
		if reg.Issuer != issuer || !validClientID(reg.ClientID) || !validBoundText(reg.Subject, 1024) || !validEmail(reg.Email) {
			return CodeStateCorrupt
		}
	}
	if state.Tokens != nil {
		if state.Registration == nil {
			return CodeStateCorrupt
		}
		if code := validateTokenSet(state.Tokens); code != "" {
			return code
		}
	}
	if state.PendingTokens != nil {
		if state.Registration == nil || state.Tokens == nil {
			return CodeStateCorrupt
		}
		if code := validateTokenSet(state.PendingTokens); code != "" {
			return code
		}
	}
	if state.QuarantinedRefreshToken != "" {
		if state.Registration == nil || state.Tokens != nil || state.PendingTokens != nil {
			return CodeStateCorrupt
		}
		if !validTokenText(state.QuarantinedRefreshToken, maxTokenBytes) {
			return CodeStateCorrupt
		}
	}
	return ""
}

func validateTokenSet(tokens *tokenSet) Code {
	if tokens.AccessToken == "" || len(tokens.AccessToken) > maxTokenBytes || tokens.RefreshToken == "" || len(tokens.RefreshToken) > maxTokenBytes || tokens.IDToken == "" || len(tokens.IDToken) > maxIDTokenBytes {
		return CodeStateCorrupt
	}
	if !strings.EqualFold(tokens.TokenType, "Bearer") || tokens.ExpiresAt.IsZero() {
		return CodeStateCorrupt
	}
	if len(tokens.Scopes) == 0 || scopeFailureCode(tokens.Scopes) != "" {
		return CodeStateCorrupt
	}
	seen := make(map[string]bool, len(tokens.Scopes))
	for _, scope := range tokens.Scopes {
		if !validScopeToken(scope) || seen[scope] {
			return CodeStateCorrupt
		}
		seen[scope] = true
	}
	return ""
}

func (a *Account) readState(repairPerms bool) (persistedState, Code) {
	if code := verifyPrivateDir(a.dir); code != "" && repairPerms {
		if repairCode := ensurePrivateDir(a.dir); repairCode != "" {
			return persistedState{}, repairCode
		}
	} else if code != "" {
		return persistedState{}, code
	}
	info, err := os.Lstat(a.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return persistedState{}, CodeStateCorrupt
		}
		return persistedState{}, CodeStateInsecure
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return persistedState{}, CodeStateInsecure
	}
	if info.Size() > maxStateBytes {
		return persistedState{}, CodeStateCorrupt
	}
	file, err := openFileNoFollow(a.statePath, os.O_RDONLY, 0)
	if err != nil {
		return persistedState{}, CodeStateInsecure
	}
	defer file.Close()
	fileInfo, err := file.Stat()
	if err != nil || !fileInfo.Mode().IsRegular() {
		return persistedState{}, CodeStateInsecure
	}
	if fileInfo.Mode().Perm()&0o077 != 0 {
		if !repairPerms {
			return persistedState{}, CodeStateInsecure
		}
		if err := file.Chmod(0o600); err != nil {
			return persistedState{}, CodeStateInsecure
		}
		fileInfo, err = file.Stat()
		if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm()&0o077 != 0 {
			return persistedState{}, CodeStateInsecure
		}
	}
	data, err := io.ReadAll(io.LimitReader(file, maxStateBytes+1))
	if err != nil || len(data) > maxStateBytes {
		return persistedState{}, CodeStateCorrupt
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var state persistedState
	if err := decoder.Decode(&state); err != nil {
		return persistedState{}, CodeStateCorrupt
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return persistedState{}, CodeStateCorrupt
	}
	if code := validatePersistedState(state); code != "" {
		return persistedState{}, code
	}
	return state, ""
}

func (a *Account) stateExists() bool {
	if code := verifyPrivateDir(a.dir); code != "" {
		return false
	}
	info, err := os.Lstat(a.statePath)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func (a *Account) writeState(state persistedState) Code {
	if code := validatePersistedState(state); code != "" {
		return code
	}
	if !platformSecureFileOpsAvailable() {
		return CodeStateInsecure
	}
	if code := ensurePrivateDir(a.dir); code != "" {
		return code
	}
	if info, err := os.Lstat(a.statePath); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return CodeStateInsecure
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return CodeStateInsecure
	}
	body, err := json.Marshal(state)
	if err != nil {
		return CodeStateCorrupt
	}
	body = append(body, '\n')
	tmp, err := os.CreateTemp(a.dir, ".account-*.tmp")
	if err != nil {
		return CodeStateInsecure
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return CodeStateInsecure
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return CodeTemporaryFailure
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return CodeTemporaryFailure
	}
	if err := tmp.Close(); err != nil {
		return CodeTemporaryFailure
	}
	if code := verifyPrivateDir(a.dir); code != "" {
		return code
	}
	if info, err := os.Lstat(a.statePath); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return CodeStateInsecure
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return CodeStateInsecure
	}
	if err := os.Rename(tmpName, a.statePath); err != nil {
		return CodeTemporaryFailure
	}
	renamed = true
	if err := syncDir(a.dir); err != nil {
		return CodeTemporaryFailure
	}
	return ""
}

func (a *Account) loadOrCreateState() (persistedState, Code) {
	if a.stateExists() {
		return a.readState(true)
	}
	if code := verifyPrivateDir(a.dir); code != "" {
		if repair := ensurePrivateDir(a.dir); repair != "" {
			return persistedState{}, repair
		}
	}
	info, err := os.Lstat(a.statePath)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return persistedState{}, CodeStateInsecure
		}
		return a.readState(true)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return persistedState{}, CodeStateInsecure
	}
	hostID, err := generateHostID(a.deps.random)
	if err != nil {
		return persistedState{}, CodeTemporaryFailure
	}
	state := persistedState{Version: stateVersion, HostID: hostID}
	if code := a.writeState(state); code != "" {
		return persistedState{}, code
	}
	return state, ""
}

func randomToken(randomBytes func([]byte) (int, error), size int) (string, error) {
	raw := make([]byte, size)
	if _, err := randomBytes(raw); err != nil {
		return "", err
	}
	return encodeBase64URL(raw), nil
}

func nowUTC(deps *dependencies) time.Time {
	return deps.now().UTC()
}
