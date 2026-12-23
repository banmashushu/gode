package mcpconfig

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"

	"gode/internal/filereplace"
)

var (
	// ErrFileModifiedExternally indicates optimistic lock verification failed because
	// the file changed on disk between preview/backup and commit.
	ErrFileModifiedExternally = errors.New("config file was modified externally")
	// ErrDuplicateJSONKey indicates an object in a JSON config file has duplicate keys.
	ErrDuplicateJSONKey = errors.New("duplicate JSON object key")
	// ErrMalformedJSON indicates a JSON config file could not be parsed cleanly.
	ErrMalformedJSON = errors.New("malformed JSON config file")
	// ErrTrailingJSONContent indicates unexpected trailing tokens after a JSON root value.
	ErrTrailingJSONContent = errors.New("trailing content after JSON document")
	// ErrMalformedTOML indicates a TOML config file could not be parsed cleanly.
	ErrMalformedTOML = errors.New("malformed TOML config file")
	// ErrUnsupportedTOMLSyntax indicates an exotic TOML construct (such as an inline
	// mcp_servers table) that cannot be locally edited without risking formatting loss.
	ErrUnsupportedTOMLSyntax = errors.New("unsupported TOML syntax for lossless local edit")
	// ErrVerificationFailed indicates post-edit or post-write verification failed.
	ErrVerificationFailed = errors.New("config patch verification failed")
	// ErrPostReplaceUnverified indicates the target file was atomically replaced on disk,
	// but the subsequent read-back verification failed or saw unexpected content.
	ErrPostReplaceUnverified = errors.New("config file replaced on disk but post-write verification failed")
	// ErrInvalidPath indicates an invalid or directory config target path.
	ErrInvalidPath = errors.New("invalid config file path")
	// ErrSymlinkOutOfBounds indicates a path resolves via symlink outside allowed roots.
	ErrSymlinkOutOfBounds = errors.New("config path resolves outside allowed roots")
	// ErrFileTooLarge indicates a config file exceeds maxMCPConfigFileBytes.
	ErrFileTooLarge = errors.New("config file exceeds maximum allowed size")
)

const (
	maxBackupCount              = 64
	maxBackupAge                = 30 * 24 * time.Hour
	maxMCPConfigFileBytes int64 = 64 << 20
)

// FileVersion captures the identity and content hash of a physical file for optimistic locking.
type FileVersion struct {
	Path    string      `json:"path"`
	Exists  bool        `json:"exists"`
	SHA256  string      `json:"sha256,omitempty"`
	Size    int64       `json:"size"`
	ModTime time.Time   `json:"mod_time,omitempty"`
	Perm    os.FileMode `json:"perm,omitempty"`
}

// Equal reports whether two FileVersions describe the exact same file existence and content.
func (v FileVersion) Equal(other FileVersion) bool {
	if v.Exists != other.Exists {
		return false
	}
	if !v.Exists {
		return true
	}
	return v.SHA256 == other.SHA256 && v.Size == other.Size
}

// BackupRecord stores metadata for one out-of-repo pre-write backup file.
type BackupRecord struct {
	FilePath      string      `json:"file_path"`
	BackupPath    string      `json:"backup_path,omitempty"`
	ExistedBefore bool        `json:"existed_before"`
	SHA256Before  string      `json:"sha256_before,omitempty"`
	SHA256After   string      `json:"sha256_after,omitempty"`
	PermBefore    os.FileMode `json:"perm_before,omitempty"`
	CreatedAt     time.Time   `json:"created_at"`
}

// PatchOptions configures optimistic locking, backups, permissions, and path bounds.
type PatchOptions struct {
	ExpectedVersion *FileVersion
	BackupDir       string
	NewFilePerm     os.FileMode
	AllowedRoots    []string
	RejectSymlink   bool
}

// PatchResult reports the outcome of a safe file patch operation.
type PatchResult struct {
	Path               string        `json:"path"`
	Changed            bool          `json:"changed"`
	Before             FileVersion   `json:"before"`
	After              FileVersion   `json:"after"`
	CandidateSHA256    string        `json:"candidate_sha256,omitempty"`
	ReplacedUnverified bool          `json:"replaced_unverified,omitempty"`
	Backup             *BackupRecord `json:"backup,omitempty"`
}

// JSONServerOp describes one upsert or removal under top-level "mcpServers".
type JSONServerOp struct {
	Name          string
	Remove        bool
	Entry         map[string]any
	MergeExisting bool
	DeleteKeys    []string
}

// TOMLServerOp describes one upsert or removal under Codex "mcp_servers.<Name>".
type TOMLServerOp struct {
	Name   string
	Remove bool
	// Spec, when non-nil, derives transport-appropriate fields, deletions, and
	// managed subtable updates (while preserving user keys like enabled/timeouts/comments).
	Spec *ServerSpec
	// Explicit field updates / removals (used when Spec == nil or to override specific keys).
	SetFields       map[string]any
	DelFields       []string
	SubtableUpdates map[string]map[string]string
	DelSubtables    []string
}

// Per-path in-process serializer locks.
var (
	pathLocksMu sync.Mutex
	pathLocks   = map[string]*sync.Mutex{}
)

func lockFilePath(resolvedPath string) func() {
	pathLocksMu.Lock()
	mu, ok := pathLocks[resolvedPath]
	if !ok {
		mu = &sync.Mutex{}
		pathLocks[resolvedPath] = mu
	}
	pathLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// ValidateConfigPath cleans filePath, resolves existing ancestor symlinks, rejects
// directories and NUL bytes, and optionally verifies the resolved path stays inside allowedRoots.
func ValidateConfigPath(filePath string, allowedRoots ...string) (string, error) {
	if strings.TrimSpace(filePath) == "" || strings.ContainsRune(filePath, 0) {
		return "", fmt.Errorf("%w: empty or NUL path", ErrInvalidPath)
	}
	abs, err := filepath.Abs(strings.TrimSpace(filePath))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	resolved, err := resolvePathWithSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
		return "", fmt.Errorf("%w: %s is a directory", ErrInvalidPath, resolved)
	}
	if len(allowedRoots) > 0 {
		ok := false
		for _, root := range allowedRoots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			absRoot, err := filepath.Abs(strings.TrimSpace(root))
			if err != nil {
				continue
			}
			resRoot, err := resolvePathWithSymlinks(absRoot)
			if err != nil {
				resRoot = filepath.Clean(absRoot)
			}
			if isPathWithinRoot(resolved, resRoot) {
				ok = true
				break
			}
		}
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrSymlinkOutOfBounds, filePath)
		}
	}
	return resolved, nil
}

func rejectIfSymlink(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil
	}
	info, err := os.Lstat(filepath.Clean(trimmed))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink rejected at %s", ErrSymlinkOutOfBounds, trimmed)
	}
	return nil
}

func resolvePathWithSymlinks(absPath string) (string, error) {
	return resolvePathWithSymlinksDepth(absPath, 0)
}

func resolvePathWithSymlinksDepth(absPath string, depth int) (string, error) {
	if depth > 40 {
		return "", fmt.Errorf("%w: too many symlink levels", ErrSymlinkOutOfBounds)
	}
	clean := filepath.Clean(absPath)
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(eval), nil
	}
	// Walk upward until we hit either a symlink (including dangling symlinks)
	// or an existing non-symlink ancestor, then re-append the non-existent tail.
	var tail []string
	cur := clean
	for {
		if info, lerr := os.Lstat(cur); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				linkTarget, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(linkTarget) {
					linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
				}
				parts := make([]string, 0, len(tail)+1)
				parts = append(parts, filepath.Clean(linkTarget))
				for i := len(tail) - 1; i >= 0; i-- {
					parts = append(parts, tail[i])
				}
				return resolvePathWithSymlinksDepth(filepath.Join(parts...), depth+1)
			}
			base := cur
			if eval, err := filepath.EvalSymlinks(cur); err == nil {
				base = filepath.Clean(eval)
			}
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, base)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isPathWithinRoot(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readFileVersionAndBytes opens path once, stats the open file descriptor, and reads
// its entire content so FileVersion and returned bytes always come from the exact same read.
func readFileVersionAndBytes(path string) (FileVersion, []byte, error) {
	ver := FileVersion{Path: filepath.Clean(path)}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ver, nil, nil
		}
		return ver, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ver, nil, err
	}
	if info.IsDir() {
		return ver, nil, fmt.Errorf("%w: %s is a directory", ErrInvalidPath, path)
	}
	if info.Size() > maxMCPConfigFileBytes {
		return ver, nil, fmt.Errorf("%w: %s (%d bytes > %d)", ErrFileTooLarge, path, info.Size(), maxMCPConfigFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMCPConfigFileBytes+1))
	if err != nil {
		return ver, nil, err
	}
	if int64(len(data)) > maxMCPConfigFileBytes {
		return ver, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrFileTooLarge, path, maxMCPConfigFileBytes)
	}
	ver.Exists = true
	ver.Size = int64(len(data))
	ver.SHA256 = sha256Hex(data)
	ver.ModTime = info.ModTime()
	ver.Perm = info.Mode().Perm()
	return ver, data, nil
}

// ReadFileVersion reads a file's existence, content SHA-256, size, modtime, and mode.
// A non-existent file returns Exists=false and err=nil; read/permission errors are returned.
func ReadFileVersion(path string) (FileVersion, error) {
	ver, _, err := readFileVersionAndBytes(path)
	return ver, err
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DefaultBackupDir returns Gode's out-of-repo protected backup directory.
func DefaultBackupDir() (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("locate backup directory: %w", err)
		}
		cfgDir = filepath.Join(home, ".config")
	}
	return filepath.Join(cfgDir, "gode", "mcp-backups"), nil
}

// CreateBackup copies filePath into an out-of-repo 0700/0600 backup directory
// after checking expectedVersion (when non-nil).
func CreateBackup(filePath, backupDir string, expectedVersion *FileVersion) (BackupRecord, error) {
	now := time.Now().UTC()
	ver, data, err := readFileVersionAndBytes(filePath)
	if err != nil {
		return BackupRecord{}, err
	}
	if expectedVersion != nil && !ver.Equal(*expectedVersion) {
		return BackupRecord{}, fmt.Errorf("%w: %s", ErrFileModifiedExternally, filePath)
	}

	rec := BackupRecord{
		FilePath:      filePath,
		ExistedBefore: ver.Exists,
		SHA256Before:  ver.SHA256,
		PermBefore:    ver.Perm,
		CreatedAt:     now,
	}
	if !ver.Exists {
		return rec, nil
	}
	if strings.TrimSpace(backupDir) == "" {
		return BackupRecord{}, fmt.Errorf("backup directory is empty")
	}

	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return BackupRecord{}, fmt.Errorf("create backup directory: %w", err)
	}
	_ = os.Chmod(backupDir, 0o700)

	randBytes := make([]byte, 6)
	_, _ = rand.Read(randBytes)
	base := sanitizeBackupToken(filepath.Base(filePath))
	backupName := fmt.Sprintf("%s-%s-%s.bak", now.Format("20060102T150405.000Z"), base, hex.EncodeToString(randBytes))
	backupPath := filepath.Join(backupDir, backupName)

	f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return BackupRecord{}, fmt.Errorf("create backup file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(backupPath)
		return BackupRecord{}, fmt.Errorf("write backup file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(backupPath)
		return BackupRecord{}, fmt.Errorf("sync backup file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(backupPath)
		return BackupRecord{}, fmt.Errorf("close backup file: %w", err)
	}

	// Re-read backup to confirm integrity.
	verifyData, err := os.ReadFile(backupPath)
	if err != nil || sha256Hex(verifyData) != ver.SHA256 {
		_ = os.Remove(backupPath)
		return BackupRecord{}, fmt.Errorf("%w: backup verification failed", ErrVerificationFailed)
	}

	rec.BackupPath = backupPath
	pruneBackups(backupDir, now)
	return rec, nil
}

func sanitizeBackupToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "config"
	}
	return b.String()
}

func pruneBackups(backupDir string, now time.Time) {
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return
	}
	type item struct {
		path    string
		modTime time.Time
	}
	var backups []item
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bak") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		backups = append(backups, item{
			path:    filepath.Join(backupDir, e.Name()),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].modTime.After(backups[j].modTime)
	})
	for i, it := range backups {
		if i >= maxBackupCount || now.Sub(it.modTime) > maxBackupAge {
			_ = os.Remove(it.path)
		}
	}
}

// postReplaceReadVersionHook is overridden only in unit tests to simulate
// post-rename read-back failures deterministically.
var postReplaceReadVersionHook = ReadFileVersion

func atomicWriteVerified(
	path string,
	content []byte,
	defaultNewPerm os.FileMode,
	expectedBefore *FileVersion,
	validateBytes func([]byte) error,
) (FileVersion, error) {
	if defaultNewPerm == 0 {
		defaultNewPerm = 0o600
	}
	beforeNow, err := ReadFileVersion(path)
	if err != nil {
		return FileVersion{}, err
	}
	if expectedBefore != nil && !beforeNow.Equal(*expectedBefore) {
		return FileVersion{}, fmt.Errorf("%w: %s", ErrFileModifiedExternally, path)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return FileVersion{}, fmt.Errorf("create parent directory %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".gode-mcp-*.tmp")
	if err != nil {
		return FileVersion{}, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return FileVersion{}, fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return FileVersion{}, fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return FileVersion{}, fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return FileVersion{}, fmt.Errorf("close temp file: %w", err)
	}

	// Re-read temp file and re-parse validate before replacing target.
	tmpBytes, err := os.ReadFile(tmpPath)
	if err != nil {
		return FileVersion{}, fmt.Errorf("re-read temp file: %w", err)
	}
	expectedHash := sha256Hex(content)
	if sha256Hex(tmpBytes) != expectedHash {
		return FileVersion{}, fmt.Errorf("%w: temp file hash mismatch", ErrVerificationFailed)
	}
	if validateBytes != nil {
		if err := validateBytes(tmpBytes); err != nil {
			return FileVersion{}, fmt.Errorf("%w: temp file validation failed: %v", ErrVerificationFailed, err)
		}
	}

	finalPerm := defaultNewPerm
	if beforeNow.Exists && beforeNow.Perm != 0 {
		finalPerm = beforeNow.Perm
	}
	if finalPerm != 0o600 {
		if err := os.Chmod(tmpPath, finalPerm); err != nil {
			return FileVersion{}, fmt.Errorf("set final permissions: %w", err)
		}
	}

	// Check the version right before every attempt: whoever holds the file open
	// on Windows may be saving a change that a retry must not overwrite.
	err = filereplace.Retry(func() error {
		preCommit, err := ReadFileVersion(path)
		if err != nil {
			return err
		}
		if expectedBefore != nil && !preCommit.Equal(*expectedBefore) {
			return fmt.Errorf("%w: %s", ErrFileModifiedExternally, path)
		}
		if err := replaceFileAtomic(tmpPath, path); err != nil {
			return fmt.Errorf("replace %s: %w", path, err)
		}
		return nil
	})
	if err != nil {
		return FileVersion{}, err
	}
	cleanupTmp = false

	// Read back final file and confirm exact SHA-256.
	after, err := postReplaceReadVersionHook(path)
	if err != nil {
		return FileVersion{}, fmt.Errorf("%w: read back %s after write: %v", ErrPostReplaceUnverified, path, err)
	}
	if !after.Exists || after.SHA256 != expectedHash {
		return after, fmt.Errorf("%w: %w: post-write SHA-256 mismatch on %s", ErrPostReplaceUnverified, ErrVerificationFailed, path)
	}
	return after, nil
}

// ============================================================================
// JSON Safe Patcher
// ============================================================================

// PatchJSONMCPFile safely applies one or more server upserts/removals inside the
// top-level "mcpServers" object of a JSON config file in ONE atomic commit.
// It preserves 64-bit integers via json.Decoder.UseNumber(), rejects duplicate
// object keys and trailing content, verifies both target updates and unselected
// sibling zero-diff, and performs zero writes/backups on semantic zero-diff.
func PatchJSONMCPFile(path string, ops []JSONServerOp, opts PatchOptions) (PatchResult, error) {
	if opts.RejectSymlink {
		if err := rejectIfSymlink(path); err != nil {
			return PatchResult{}, err
		}
	}
	resolved, err := ValidateConfigPath(path, opts.AllowedRoots...)
	if err != nil {
		return PatchResult{}, err
	}
	unlock := lockFilePath(resolved)
	defer unlock()

	if opts.RejectSymlink {
		if err := rejectIfSymlink(path); err != nil {
			return PatchResult{}, err
		}
	}

	beforeVer, origBytes, err := readFileVersionAndBytes(resolved)
	if err != nil {
		return PatchResult{}, err
	}
	if opts.ExpectedVersion != nil && !beforeVer.Equal(*opts.ExpectedVersion) {
		return PatchResult{}, fmt.Errorf("%w: %s", ErrFileModifiedExternally, resolved)
	}

	nextBytes, changed, err := ComputePatchedJSON(origBytes, ops)
	if err != nil {
		return PatchResult{}, err
	}
	if !changed {
		return PatchResult{
			Path:    resolved,
			Changed: false,
			Before:  beforeVer,
			After:   beforeVer,
		}, nil
	}

	// Lock version for backup & commit checks.
	expectedLock := beforeVer
	if opts.ExpectedVersion != nil {
		expectedLock = *opts.ExpectedVersion
	}

	var backupRec *BackupRecord
	if strings.TrimSpace(opts.BackupDir) != "" {
		rec, berr := CreateBackup(resolved, opts.BackupDir, &expectedLock)
		if berr != nil {
			return PatchResult{}, berr
		}
		backupRec = &rec
	}

	candidateHash := sha256Hex(nextBytes)
	afterVer, err := atomicWriteVerified(resolved, nextBytes, opts.NewFilePerm, &expectedLock, func(b []byte) error {
		_, decErr := decodeStrictJSONObject(b)
		return decErr
	})
	if err != nil {
		unverified := errors.Is(err, ErrPostReplaceUnverified)
		return PatchResult{
			Path:               resolved,
			Changed:            unverified,
			Before:             beforeVer,
			After:              afterVer,
			CandidateSHA256:    candidateHash,
			ReplacedUnverified: unverified,
			Backup:             backupRec,
		}, err
	}
	if backupRec != nil {
		backupRec.SHA256After = afterVer.SHA256
	}
	return PatchResult{
		Path:            resolved,
		Changed:         true,
		Before:          beforeVer,
		After:           afterVer,
		CandidateSHA256: candidateHash,
		Backup:          backupRec,
	}, nil
}

// ComputePatchedJSON computes the patched JSON bytes for ops without touching disk,
// performing strict decoding (UseNumber + duplicate key rejection + trailing token rejection)
// and bidirectional verification of both target changes and non-target zero-diff.
func ComputePatchedJSON(origBytes []byte, ops []JSONServerOp) ([]byte, bool, error) {
	if len(ops) == 0 {
		return origBytes, false, nil
	}
	for _, op := range ops {
		if strings.TrimSpace(op.Name) == "" {
			return nil, false, fmt.Errorf("JSON server op has empty name")
		}
		if !op.Remove && op.Entry == nil {
			return nil, false, fmt.Errorf("JSON upsert op for %q has nil entry", op.Name)
		}
	}

	origRoot, err := decodeStrictJSONObject(origBytes)
	if err != nil {
		return nil, false, err
	}

	nextRoot := deepCloneJSONMap(origRoot)

	var servers map[string]any
	if rawServers, exists := nextRoot["mcpServers"]; exists && rawServers != nil {
		m, ok := rawServers.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("%w: mcpServers must be a JSON object", ErrMalformedJSON)
		}
		servers = m
	}

	hasUpsert := false
	for _, op := range ops {
		if !op.Remove {
			hasUpsert = true
			break
		}
	}
	if servers == nil && hasUpsert {
		servers = map[string]any{}
		nextRoot["mcpServers"] = servers
	}

	// Track final expected state for each targeted server.
	expectedOps := make(map[string]JSONServerOp, len(ops))
	for _, op := range ops {
		if op.Remove {
			if servers != nil {
				delete(servers, op.Name)
			}
			expectedOps[op.Name] = JSONServerOp{Name: op.Name, Remove: true}
			continue
		}
		normEntry, err := normalizeJSONValue(op.Entry)
		if err != nil {
			return nil, false, fmt.Errorf("normalize entry for %q: %w", op.Name, err)
		}
		normMap, ok := normEntry.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("entry for %q must be an object", op.Name)
		}
		var finalMap map[string]any
		if op.MergeExisting {
			if existingRaw, exists := servers[op.Name]; exists && existingRaw != nil {
				existingMap, ok := existingRaw.(map[string]any)
				if !ok {
					return nil, false, fmt.Errorf("%w: existing mcpServers.%s entry is not a JSON object", ErrMalformedJSON, op.Name)
				}
				finalMap = mergeJSONServerMap(existingMap, normMap, op.DeleteKeys)
			} else {
				finalMap = deepCloneJSONMap(normMap)
			}
		} else {
			finalMap = deepCloneJSONMap(normMap)
		}
		servers[op.Name] = finalMap
		expectedOps[op.Name] = JSONServerOp{
			Name:          op.Name,
			Remove:        false,
			Entry:         finalMap,
			MergeExisting: op.MergeExisting,
			DeleteKeys:    append([]string(nil), op.DeleteKeys...),
		}
	}

	// Semantic zero-diff check: if no effective change, do not rewrite.
	if deepEqualJSON(origRoot, nextRoot) {
		return origBytes, false, nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(nextRoot); err != nil {
		return nil, false, fmt.Errorf("encode patched JSON: %w", err)
	}
	outBytes := buf.Bytes()

	// Bidirectional verification on round-tripped output bytes.
	afterRoot, err := decodeStrictJSONObject(outBytes)
	if err != nil {
		return nil, false, fmt.Errorf("%w: round-trip parse failed: %v", ErrVerificationFailed, err)
	}
	if err := verifyJSONBidirectional(origRoot, afterRoot, expectedOps); err != nil {
		return nil, false, err
	}

	return outBytes, true, nil
}

// mergeJSONServerMap merges managed keys from entry into a deep clone of existing,
// preserving unmodeled client-specific keys (e.g. timeout, disabled, alwaysAllow)
// while removing keys listed in deleteKeys (or inferred stale cross-transport keys
// when deleteKeys is empty).
func mergeJSONServerMap(existing, entry map[string]any, deleteKeys []string) map[string]any {
	merged := deepCloneJSONMap(existing)
	if len(deleteKeys) > 0 {
		for _, k := range deleteKeys {
			delete(merged, k)
		}
	} else {
		_, hasURL := entry["url"]
		_, hasServerURL := entry["serverUrl"]
		_, hasCmd := entry["command"]
		if hasURL || hasServerURL {
			delete(merged, "command")
			delete(merged, "args")
			delete(merged, "env")
			if hasURL && !hasServerURL {
				delete(merged, "serverUrl")
			}
			if hasServerURL && !hasURL {
				delete(merged, "url")
			}
		} else if hasCmd {
			delete(merged, "type")
			delete(merged, "url")
			delete(merged, "serverUrl")
			delete(merged, "headers")
		}
	}
	for k, v := range entry {
		merged[k] = deepCloneJSONVal(v)
	}
	return merged
}

func verifyJSONBidirectional(origRoot, afterRoot map[string]any, expectedOps map[string]JSONServerOp) error {
	// 1. All top-level keys except "mcpServers" must be identical.
	for k, origVal := range origRoot {
		if k == "mcpServers" {
			continue
		}
		afterVal, ok := afterRoot[k]
		if !ok || !deepEqualJSON(origVal, afterVal) {
			return fmt.Errorf("%w: non-target top-level key %q changed", ErrVerificationFailed, k)
		}
	}
	for k := range afterRoot {
		if k == "mcpServers" {
			continue
		}
		if _, ok := origRoot[k]; !ok {
			return fmt.Errorf("%w: unexpected top-level key %q added", ErrVerificationFailed, k)
		}
	}

	origServers, _ := origRoot["mcpServers"].(map[string]any)
	afterServers, _ := afterRoot["mcpServers"].(map[string]any)

	// 2. All non-target entries in mcpServers must be zero-diff.
	for name, origEntry := range origServers {
		if _, targeted := expectedOps[name]; targeted {
			continue
		}
		afterEntry, ok := afterServers[name]
		if !ok || !deepEqualJSON(origEntry, afterEntry) {
			return fmt.Errorf("%w: unselected mcpServers entry %q changed", ErrVerificationFailed, name)
		}
	}
	for name := range afterServers {
		if _, targeted := expectedOps[name]; targeted {
			continue
		}
		if _, ok := origServers[name]; !ok {
			return fmt.Errorf("%w: unexpected mcpServers entry %q added", ErrVerificationFailed, name)
		}
	}

	// 3. All targeted entries must match exact expected state.
	for name, op := range expectedOps {
		afterEntry, exists := afterServers[name]
		if op.Remove {
			if exists {
				return fmt.Errorf("%w: removed server %q still present", ErrVerificationFailed, name)
			}
			continue
		}
		if !exists || !deepEqualJSON(afterEntry, op.Entry) {
			return fmt.Errorf("%w: upserted server %q does not match expected entry", ErrVerificationFailed, name)
		}
	}
	return nil
}

func decodeStrictJSONObject(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	if err := validateStrictJSON(trimmed); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedJSON, err)
	}
	if root == nil {
		return nil, fmt.Errorf("%w: root must be a JSON object", ErrMalformedJSON)
	}
	return root, nil
}

// validateStrictJSON walks the entire JSON token stream using UseNumber(), rejecting
// malformed syntax, duplicate object keys at any nesting depth, non-object roots,
// and trailing tokens after the root value.
func validateStrictJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return fmt.Errorf("%w: root value must be a JSON object", ErrMalformedJSON)
	}
	if err := validateJSONObjectBody(dec); err != nil {
		return err
	}
	if extra, err := dec.Token(); err != io.EOF {
		if err != nil {
			return fmt.Errorf("%w: %v", ErrTrailingJSONContent, err)
		}
		return fmt.Errorf("%w: unexpected token %v", ErrTrailingJSONContent, extra)
	}
	return nil
}

func validateJSONObjectBody(dec *json.Decoder) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("%w: expected object key string", ErrMalformedJSON)
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateJSONKey, key)
		}
		seen[key] = struct{}{}
		if err := validateJSONValue(dec); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return fmt.Errorf("%w: expected '}'", ErrMalformedJSON)
	}
	return nil
}

func validateJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return validateJSONObjectBody(dec)
	case '[':
		for dec.More() {
			if err := validateJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrMalformedJSON, err)
		}
		if d, ok := endTok.(json.Delim); !ok || d != ']' {
			return fmt.Errorf("%w: expected ']'", ErrMalformedJSON)
		}
		return nil
	default:
		return fmt.Errorf("%w: unexpected delimiter %q", ErrMalformedJSON, delim)
	}
}

func normalizeJSONValue(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func deepCloneJSONMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCloneJSONVal(v)
	}
	return out
}

func deepCloneJSONVal(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return deepCloneJSONMap(tv)
	case []any:
		cp := make([]any, len(tv))
		for i := range tv {
			cp[i] = deepCloneJSONVal(tv[i])
		}
		return cp
	default:
		return tv
	}
}

func deepEqualJSON(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			bvItem, exists := bv[k]
			if !exists || !deepEqualJSON(v, bvItem) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !deepEqualJSON(av[i], bv[i]) {
				return false
			}
		}
		return true
	case json.Number:
		return jsonNumberEquals(av, b)
	default:
		if bn, ok := b.(json.Number); ok {
			return jsonNumberEquals(bn, a)
		}
		return reflect.DeepEqual(a, b)
	}
}

func jsonNumberEquals(n json.Number, other any) bool {
	switch ov := other.(type) {
	case json.Number:
		return n.String() == ov.String()
	case int:
		return n.String() == strconv.Itoa(ov)
	case int8:
		return n.String() == strconv.FormatInt(int64(ov), 10)
	case int16:
		return n.String() == strconv.FormatInt(int64(ov), 10)
	case int32:
		return n.String() == strconv.FormatInt(int64(ov), 10)
	case int64:
		return n.String() == strconv.FormatInt(ov, 10)
	case uint:
		return n.String() == strconv.FormatUint(uint64(ov), 10)
	case uint8:
		return n.String() == strconv.FormatUint(uint64(ov), 10)
	case uint16:
		return n.String() == strconv.FormatUint(uint64(ov), 10)
	case uint32:
		return n.String() == strconv.FormatUint(uint64(ov), 10)
	case uint64:
		return n.String() == strconv.FormatUint(ov, 10)
	case float32:
		f, err := n.Float64()
		return err == nil && f == float64(ov)
	case float64:
		f, err := n.Float64()
		return err == nil && f == ov
	default:
		return false
	}
}

// ============================================================================
// Codex TOML Safe Patcher
// ============================================================================

// PatchCodexTOMLFile safely applies one or more server upserts/removals under
// "mcp_servers" in a Codex config.toml file in ONE atomic commit.
//
// It parses and validates the file via go-toml/v2, locates targets across all valid
// TOML forms (bare/double-quoted/single-quoted table headers, subtables, and dotted
// keys), updates target fields locally while preserving comments, enabled=false,
// timeouts, and unrelated subtables, rejects malformed TOML or uneditable inline-table
// constructs without touching disk, verifies bidirectional equivalence, and skips
// disk writes/backups on zero-diff.
func PatchCodexTOMLFile(path string, ops []TOMLServerOp, opts PatchOptions) (PatchResult, error) {
	if opts.RejectSymlink {
		if err := rejectIfSymlink(path); err != nil {
			return PatchResult{}, err
		}
	}
	resolved, err := ValidateConfigPath(path, opts.AllowedRoots...)
	if err != nil {
		return PatchResult{}, err
	}
	unlock := lockFilePath(resolved)
	defer unlock()

	if opts.RejectSymlink {
		if err := rejectIfSymlink(path); err != nil {
			return PatchResult{}, err
		}
	}

	beforeVer, origBytes, err := readFileVersionAndBytes(resolved)
	if err != nil {
		return PatchResult{}, err
	}
	if opts.ExpectedVersion != nil && !beforeVer.Equal(*opts.ExpectedVersion) {
		return PatchResult{}, fmt.Errorf("%w: %s", ErrFileModifiedExternally, resolved)
	}

	nextBytes, changed, err := ComputePatchedCodexTOML(origBytes, ops)
	if err != nil {
		return PatchResult{}, err
	}
	if !changed {
		return PatchResult{
			Path:    resolved,
			Changed: false,
			Before:  beforeVer,
			After:   beforeVer,
		}, nil
	}

	expectedLock := beforeVer
	if opts.ExpectedVersion != nil {
		expectedLock = *opts.ExpectedVersion
	}

	var backupRec *BackupRecord
	if strings.TrimSpace(opts.BackupDir) != "" {
		rec, berr := CreateBackup(resolved, opts.BackupDir, &expectedLock)
		if berr != nil {
			return PatchResult{}, berr
		}
		backupRec = &rec
	}

	candidateHash := sha256Hex(nextBytes)
	afterVer, err := atomicWriteVerified(resolved, nextBytes, opts.NewFilePerm, &expectedLock, func(b []byte) error {
		var check map[string]any
		return toml.Unmarshal(b, &check)
	})
	if err != nil {
		unverified := errors.Is(err, ErrPostReplaceUnverified)
		return PatchResult{
			Path:               resolved,
			Changed:            unverified,
			Before:             beforeVer,
			After:              afterVer,
			CandidateSHA256:    candidateHash,
			ReplacedUnverified: unverified,
			Backup:             backupRec,
		}, err
	}
	if backupRec != nil {
		backupRec.SHA256After = afterVer.SHA256
	}
	return PatchResult{
		Path:            resolved,
		Changed:         true,
		Before:          beforeVer,
		After:           afterVer,
		CandidateSHA256: candidateHash,
		Backup:          backupRec,
	}, nil
}

type tomlExprKind int

const (
	tomlExprComment tomlExprKind = iota
	tomlExprTable
	tomlExprArrayTable
	tomlExprKeyValue
)

type tomlExpr struct {
	kind       tomlExprKind
	lineStart  int
	lineEnd    int
	tokenStart int
	tokenEnd   int
	keys       []string // key segments of this expression
	tablePath  []string // enclosing [table] path when kind == tomlExprKeyValue
	fullPath   []string // tablePath + keys (for KeyValue) or keys (for Table/ArrayTable)
	valStart   int
	valEnd     int
	valKind    unstable.Kind
}

type tomlByteEdit struct {
	start       int
	end         int
	replacement string
}

type resolvedTOMLOp struct {
	name            string
	remove          bool
	desiredFields   map[string]any
	deleteFields    map[string]bool
	subtableUpdates map[string]map[string]string
	deleteSubtables map[string]bool
}

func resolveTOMLOp(op TOMLServerOp) (resolvedTOMLOp, error) {
	name := strings.TrimSpace(op.Name)
	if name == "" {
		return resolvedTOMLOp{}, fmt.Errorf("TOML server op has empty name")
	}
	r := resolvedTOMLOp{
		name:            name,
		remove:          op.Remove,
		desiredFields:   map[string]any{},
		deleteFields:    map[string]bool{},
		subtableUpdates: map[string]map[string]string{},
		deleteSubtables: map[string]bool{},
	}
	if op.Remove {
		return r, nil
	}

	if op.Spec != nil {
		spec := op.Spec.Normalized()
		switch spec.Transport {
		case TransportSSE:
			return resolvedTOMLOp{}, fmt.Errorf("%w: Codex ACP 不支持 SSE，请改用 Streamable HTTP", ErrUnsupportedTOMLSyntax)
		case TransportHTTP:
			r.desiredFields["url"] = spec.URL
			r.deleteFields["type"] = true
			r.deleteFields["command"] = true
			r.deleteFields["args"] = true
			r.deleteSubtables["env"] = true

			bearerEnv, envHeaders, literalHeaders := splitCodexHeaders(spec.Headers)
			if bearerEnv != "" {
				r.desiredFields["bearer_token_env_var"] = bearerEnv
			} else {
				r.deleteFields["bearer_token_env_var"] = true
			}
			if len(envHeaders) > 0 {
				r.subtableUpdates["env_http_headers"] = envHeaders
			} else {
				r.deleteSubtables["env_http_headers"] = true
			}
			if len(literalHeaders) > 0 {
				r.subtableUpdates["http_headers"] = literalHeaders
			} else {
				r.deleteSubtables["http_headers"] = true
			}
		case TransportStdio:
			r.desiredFields["command"] = spec.Command
			if len(spec.Args) > 0 {
				r.desiredFields["args"] = append([]string(nil), spec.Args...)
			} else {
				r.deleteFields["args"] = true
			}
			r.deleteFields["type"] = true
			r.deleteFields["url"] = true
			r.deleteFields["bearer_token_env_var"] = true
			r.deleteSubtables["http_headers"] = true
			r.deleteSubtables["env_http_headers"] = true
			if len(spec.Env) > 0 {
				envCopy := make(map[string]string, len(spec.Env))
				for k, v := range spec.Env {
					envCopy[k] = v
				}
				r.subtableUpdates["env"] = envCopy
			} else {
				r.deleteSubtables["env"] = true
			}
		default:
			return resolvedTOMLOp{}, fmt.Errorf("unsupported transport %q for Codex TOML", spec.Transport)
		}
	}

	for k, v := range op.SetFields {
		r.desiredFields[k] = v
		delete(r.deleteFields, k)
	}
	for _, k := range op.DelFields {
		r.deleteFields[k] = true
		delete(r.desiredFields, k)
	}
	for sub, kv := range op.SubtableUpdates {
		cp := make(map[string]string, len(kv))
		for k, v := range kv {
			cp[k] = v
		}
		r.subtableUpdates[sub] = cp
		delete(r.deleteSubtables, sub)
	}
	for _, sub := range op.DelSubtables {
		r.deleteSubtables[sub] = true
		delete(r.subtableUpdates, sub)
	}
	return r, nil
}

func splitCodexHeaders(headers map[string]string) (bearerEnv string, envHeaders map[string]string, literalHeaders map[string]string) {
	if len(headers) == 0 {
		return "", nil, nil
	}
	envHeaders = map[string]string{}
	literalHeaders = map[string]string{}
	for _, k := range sortedMapKeys(headers) {
		v := headers[k]
		if strings.EqualFold(k, "Authorization") {
			if envName, ok := ExtractBearerEnvVarName(v); ok && bearerEnv == "" {
				bearerEnv = envName
				continue
			}
		}
		if envName, ok := ExtractPureEnvVarName(strings.TrimSpace(v)); ok {
			envHeaders[k] = envName
			continue
		}
		literalHeaders[k] = v
	}
	if len(envHeaders) == 0 {
		envHeaders = nil
	}
	if len(literalHeaders) == 0 {
		literalHeaders = nil
	}
	return bearerEnv, envHeaders, literalHeaders
}

// ComputePatchedCodexTOML computes the updated Codex TOML document in memory,
// performing full go-toml/v2 validation, lossless local edits, and bidirectional
// verification of target fields and non-target zero-diff.
func ComputePatchedCodexTOML(origBytes []byte, ops []TOMLServerOp) ([]byte, bool, error) {
	if len(ops) == 0 {
		return origBytes, false, nil
	}

	// Deduplicate ops by server name (last wins) while keeping deterministic order.
	resolvedOrder := make([]string, 0, len(ops))
	resolvedMap := make(map[string]resolvedTOMLOp, len(ops))
	for _, op := range ops {
		r, err := resolveTOMLOp(op)
		if err != nil {
			return nil, false, err
		}
		if _, exists := resolvedMap[r.name]; !exists {
			resolvedOrder = append(resolvedOrder, r.name)
		}
		resolvedMap[r.name] = r
	}

	// Step 1: Parse original TOML completely using go-toml/v2.
	origDoc := map[string]any{}
	if len(bytes.TrimSpace(origBytes)) > 0 {
		if err := toml.Unmarshal(origBytes, &origDoc); err != nil {
			return nil, false, fmt.Errorf("%w: %v", ErrMalformedTOML, err)
		}
	}

	// Step 2: Parse exact expression spans with unstable.Parser (never retaining *Node).
	exprs, err := scanTOMLExpressions(origBytes)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrMalformedTOML, err)
	}

	// Step 3: Reject unsupported inline-table or array-table constructs for mcp_servers.
	for _, ex := range exprs {
		if ex.kind == tomlExprArrayTable && len(ex.fullPath) >= 1 && ex.fullPath[0] == "mcp_servers" {
			return nil, false, fmt.Errorf("%w: array table [[mcp_servers]]", ErrUnsupportedTOMLSyntax)
		}
		if ex.kind == tomlExprKeyValue && len(ex.fullPath) == 1 && ex.fullPath[0] == "mcp_servers" {
			return nil, false, fmt.Errorf("%w: inline table mcp_servers = { ... }", ErrUnsupportedTOMLSyntax)
		}
		if ex.kind == tomlExprKeyValue && len(ex.fullPath) == 2 && ex.fullPath[0] == "mcp_servers" {
			if _, targeted := resolvedMap[ex.fullPath[1]]; targeted && ex.valKind == unstable.InlineTable {
				return nil, false, fmt.Errorf("%w: inline table mcp_servers.%s = { ... }", ErrUnsupportedTOMLSyntax, ex.fullPath[1])
			}
		}
	}

	nl := "\n"
	if bytes.Contains(origBytes, []byte("\r\n")) {
		nl = "\r\n"
	}

	origServers, _ := origDoc["mcp_servers"].(map[string]any)
	var edits []tomlByteEdit
	var appendBlocks []string
	// Track insertion text keyed by byte offset (in case multiple fields insert at the same offset).
	insertions := map[int][]string{}

	for _, name := range resolvedOrder {
		rop := resolvedMap[name]
		var origEntry map[string]any
		if origServers != nil {
			origEntry, _ = origServers[name].(map[string]any)
		}

		if rop.remove {
			if origEntry == nil {
				continue // already absent -> zero-diff
			}
			// Remove all table headers & key-values belonging to ["mcp_servers", name, ...].
			for _, ex := range exprs {
				if (ex.kind == tomlExprTable && len(ex.fullPath) >= 2 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name) ||
					(ex.kind == tomlExprKeyValue && len(ex.fullPath) >= 2 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name) {
					edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
				}
			}
			continue
		}

		// Upsert mode:
		// Locate existing structures for this server.
		var mainTableIdx = -1
		mainTableLastKVEnd := -1
		var dottedExprs []tomlExpr
		subtableHeaderIdx := map[string]int{}
		subtableLastKVEnd := map[string]int{}
		subtableInlineKV := map[string]tomlExpr{}

		for i, ex := range exprs {
			if ex.kind == tomlExprTable && len(ex.fullPath) >= 2 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name {
				if len(ex.fullPath) == 2 {
					mainTableIdx = i
					mainTableLastKVEnd = ex.lineEnd
				} else if len(ex.fullPath) == 3 {
					sub := ex.fullPath[2]
					subtableHeaderIdx[sub] = i
					subtableLastKVEnd[sub] = ex.lineEnd
				}
			}
			if ex.kind == tomlExprKeyValue && len(ex.fullPath) >= 3 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name {
				if len(ex.fullPath) == 3 && ex.valKind == unstable.InlineTable {
					subtableInlineKV[ex.fullPath[2]] = ex
				}
				if len(ex.tablePath) == 2 && ex.tablePath[0] == "mcp_servers" && ex.tablePath[1] == name {
					mainTableLastKVEnd = ex.lineEnd
				} else if len(ex.tablePath) == 3 && ex.tablePath[0] == "mcp_servers" && ex.tablePath[1] == name {
					subtableLastKVEnd[ex.tablePath[2]] = ex.lineEnd
				} else {
					dottedExprs = append(dottedExprs, ex)
				}
			}
		}

		handledFields := map[string]bool{}
		survivingDotted := false
		var lastSurvivingDotted tomlExpr
		hasLastSurvivingDotted := false

		// 1. Update or delete existing direct KeyValues under mcp_servers.<name>.<field>.
		for _, ex := range exprs {
			if ex.kind != tomlExprKeyValue || len(ex.fullPath) < 3 || ex.fullPath[0] != "mcp_servers" || ex.fullPath[1] != name {
				continue
			}
			field := ex.fullPath[2]
			isDotted := !(len(ex.tablePath) >= 2 && ex.tablePath[0] == "mcp_servers" && ex.tablePath[1] == name)

			// Direct scalar/array field: fullPath == ["mcp_servers", name, field].
			if len(ex.fullPath) == 3 {
				if rop.deleteFields[field] || rop.deleteSubtables[field] {
					edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
					continue
				}
				if desiredVal, ok := rop.desiredFields[field]; ok {
					handledFields[field] = true
					existingVal := origEntry[field]
					if !deepEqualTOML(existingVal, desiredVal) {
						formatted, ferr := formatTOMLValue(desiredVal)
						if ferr != nil {
							return nil, false, ferr
						}
						edits = append(edits, tomlByteEdit{start: ex.valStart, end: ex.valEnd, replacement: formatted})
					}
					if isDotted {
						survivingDotted = true
						lastSurvivingDotted = ex
						hasLastSurvivingDotted = true
					}
					continue
				}
				if isDotted {
					survivingDotted = true
					lastSurvivingDotted = ex
					hasLastSurvivingDotted = true
				}
				continue
			}

			// Nested key under subtable (len(fullPath) >= 4): e.g., mcp_servers.gode.env.FOO
			subName := ex.fullPath[2]
			if rop.deleteSubtables[subName] {
				edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
				continue
			}
			if isDotted {
				survivingDotted = true
				lastSurvivingDotted = ex
				hasLastSurvivingDotted = true
			}
		}

		// 2. Delete requested subtable headers (e.g. switching stdio -> http deletes [mcp_servers.x.env]).
		for sub := range rop.deleteSubtables {
			for _, ex := range exprs {
				if ex.kind == tomlExprTable && len(ex.fullPath) >= 3 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name && ex.fullPath[2] == sub {
					edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
				}
			}
		}

		// 3. Handle subtable updates (http_headers, env_http_headers, env).
		pendingNewSubtables := map[string]map[string]string{}
		for _, sub := range sortedMapOfMapsKeys(rop.subtableUpdates) {
			desiredMap := rop.subtableUpdates[sub]
			var existingSub map[string]any
			if origEntry != nil {
				existingSub, _ = origEntry[sub].(map[string]any)
			}
			if stringMapEqualsAnyMap(desiredMap, existingSub) {
				continue // already exact match -> preserve verbatim
			}

			if inlineKV, ok := subtableInlineKV[sub]; ok {
				edits = append(edits, tomlByteEdit{
					start:       inlineKV.valStart,
					end:         inlineKV.valEnd,
					replacement: formatTOMLInlineStringMap(desiredMap),
				})
				continue
			}

			if _, hasHeader := subtableHeaderIdx[sub]; hasHeader {
				// Update existing subtable keys in place, delete removed keys, append missing keys.
				handledSubKeys := map[string]bool{}
				for _, ex := range exprs {
					if ex.kind != tomlExprKeyValue || len(ex.fullPath) != 4 || ex.fullPath[0] != "mcp_servers" || ex.fullPath[1] != name || ex.fullPath[2] != sub {
						continue
					}
					k := ex.fullPath[3]
					if wantV, exists := desiredMap[k]; exists {
						handledSubKeys[k] = true
						if existingSub == nil || !deepEqualTOML(existingSub[k], wantV) {
							edits = append(edits, tomlByteEdit{
								start:       ex.valStart,
								end:         ex.valEnd,
								replacement: formatTOMLString(wantV),
							})
						}
					} else {
						edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
					}
				}
				var missingLines []string
				for _, k := range sortedMapKeys(desiredMap) {
					if handledSubKeys[k] {
						continue
					}
					missingLines = append(missingLines, fmt.Sprintf("%s = %s%s", formatTOMLKey(k), formatTOMLString(desiredMap[k]), nl))
				}
				if len(missingLines) > 0 {
					insPos := subtableLastKVEnd[sub]
					insertions[insPos] = append(insertions[insPos], strings.Join(missingLines, ""))
				}
				continue
			}

			// Remove any old dotted keys for this subtable and append a fresh subtable block.
			for _, ex := range exprs {
				if ex.kind == tomlExprKeyValue && len(ex.fullPath) >= 4 && ex.fullPath[0] == "mcp_servers" && ex.fullPath[1] == name && ex.fullPath[2] == sub {
					edits = append(edits, tomlByteEdit{start: ex.lineStart, end: ex.lineEnd, replacement: ""})
				}
			}
			pendingNewSubtables[sub] = desiredMap
		}

		// 4. Insert missing desiredFields.
		missingFields := orderedMissingTOMLFields(rop.desiredFields, handledFields)
		if len(missingFields) > 0 {
			if mainTableIdx >= 0 {
				var lines strings.Builder
				for _, f := range missingFields {
					fv, ferr := formatTOMLValue(rop.desiredFields[f])
					if ferr != nil {
						return nil, false, ferr
					}
					lines.WriteString(formatTOMLKey(f))
					lines.WriteString(" = ")
					lines.WriteString(fv)
					lines.WriteString(nl)
				}
				insertions[mainTableLastKVEnd] = append(insertions[mainTableLastKVEnd], lines.String())
			} else if survivingDotted && hasLastSurvivingDotted {
				// Stay consistent with TOML 1.0: cannot declare [mcp_servers.<name>]
				// when dotted keys for mcp_servers.<name> remain in the document.
				prefix := ""
				if len(lastSurvivingDotted.tablePath) == 0 {
					prefix = "mcp_servers." + formatTOMLKey(name) + "."
				} else if len(lastSurvivingDotted.tablePath) == 1 && lastSurvivingDotted.tablePath[0] == "mcp_servers" {
					prefix = formatTOMLKey(name) + "."
				} else {
					return nil, false, fmt.Errorf("%w: unexpected dotted table path for %s", ErrUnsupportedTOMLSyntax, name)
				}
				var lines strings.Builder
				for _, f := range missingFields {
					fv, ferr := formatTOMLValue(rop.desiredFields[f])
					if ferr != nil {
						return nil, false, ferr
					}
					lines.WriteString(prefix)
					lines.WriteString(formatTOMLKey(f))
					lines.WriteString(" = ")
					lines.WriteString(fv)
					lines.WriteString(nl)
				}
				insertions[lastSurvivingDotted.lineEnd] = append(insertions[lastSurvivingDotted.lineEnd], lines.String())
			} else {
				// Brand new [mcp_servers.<name>] section (or all prior dotted keys were removed).
				var blk strings.Builder
				blk.WriteString("[mcp_servers.")
				blk.WriteString(formatTOMLKey(name))
				blk.WriteString("]")
				blk.WriteString(nl)
				for _, f := range missingFields {
					fv, ferr := formatTOMLValue(rop.desiredFields[f])
					if ferr != nil {
						return nil, false, ferr
					}
					blk.WriteString(formatTOMLKey(f))
					blk.WriteString(" = ")
					blk.WriteString(fv)
					blk.WriteString(nl)
				}
				for _, sub := range sortedMapOfMapsKeys(pendingNewSubtables) {
					blk.WriteString(nl)
					blk.WriteString("[mcp_servers.")
					blk.WriteString(formatTOMLKey(name))
					blk.WriteString(".")
					blk.WriteString(formatTOMLKey(sub))
					blk.WriteString("]")
					blk.WriteString(nl)
					kv := pendingNewSubtables[sub]
					for _, k := range sortedMapKeys(kv) {
						blk.WriteString(formatTOMLKey(k))
						blk.WriteString(" = ")
						blk.WriteString(formatTOMLString(kv[k]))
						blk.WriteString(nl)
					}
					delete(pendingNewSubtables, sub)
				}
				appendBlocks = append(appendBlocks, blk.String())
			}
		}

		// Any remaining new subtables (for an existing table/dotted server).
		for _, sub := range sortedMapOfMapsKeys(pendingNewSubtables) {
			if survivingDotted && hasLastSurvivingDotted && mainTableIdx < 0 {
				// Use inline table dotted key so we never reopen a dotted-defined table.
				prefix := "mcp_servers." + formatTOMLKey(name) + "."
				if len(lastSurvivingDotted.tablePath) == 1 && lastSurvivingDotted.tablePath[0] == "mcp_servers" {
					prefix = formatTOMLKey(name) + "."
				}
				line := fmt.Sprintf("%s%s = %s%s", prefix, formatTOMLKey(sub), formatTOMLInlineStringMap(pendingNewSubtables[sub]), nl)
				insertions[lastSurvivingDotted.lineEnd] = append(insertions[lastSurvivingDotted.lineEnd], line)
				continue
			}
			var blk strings.Builder
			blk.WriteString("[mcp_servers.")
			blk.WriteString(formatTOMLKey(name))
			blk.WriteString(".")
			blk.WriteString(formatTOMLKey(sub))
			blk.WriteString("]")
			blk.WriteString(nl)
			kv := pendingNewSubtables[sub]
			for _, k := range sortedMapKeys(kv) {
				blk.WriteString(formatTOMLKey(k))
				blk.WriteString(" = ")
				blk.WriteString(formatTOMLString(kv[k]))
				blk.WriteString(nl)
			}
			appendBlocks = append(appendBlocks, blk.String())
		}
		_ = dottedExprs
	}

	// Merge point insertions into edits.
	for pos, chunks := range insertions {
		text := strings.Join(chunks, "")
		// Ensure a newline precedes insertion if inserting at EOF without trailing newline.
		if pos == len(origBytes) && pos > 0 && origBytes[pos-1] != '\n' {
			text = nl + text
		}
		edits = append(edits, tomlByteEdit{start: pos, end: pos, replacement: text})
	}

	if len(edits) == 0 && len(appendBlocks) == 0 {
		return origBytes, false, nil
	}

	nextBytes, err := applyTOMLByteEdits(origBytes, edits, appendBlocks, nl)
	if err != nil {
		return nil, false, err
	}

	// Step 4: Round-trip parse & bidirectional verification.
	afterDoc := map[string]any{}
	if len(bytes.TrimSpace(nextBytes)) > 0 {
		if err := toml.Unmarshal(nextBytes, &afterDoc); err != nil {
			return nil, false, fmt.Errorf("%w: resulting TOML failed to parse: %v", ErrVerificationFailed, err)
		}
	}

	// Semantic zero-diff check: if parsed document is identical and nothing changed, skip write.
	if deepEqualTOML(origDoc, afterDoc) {
		return origBytes, false, nil
	}

	if err := verifyTOMLBidirectional(origDoc, afterDoc, resolvedMap); err != nil {
		return nil, false, err
	}

	return nextBytes, true, nil
}

func applyTOMLByteEdits(orig []byte, edits []tomlByteEdit, appendBlocks []string, nl string) ([]byte, error) {
	// Sort by start desc, then end desc so replacements apply cleanly from right to left.
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start > edits[j].start
		}
		return edits[i].end > edits[j].end
	})

	// Check for overlapping ranges (adjacent insertions at same offset are merged before this).
	for i := 0; i < len(edits)-1; i++ {
		if edits[i].start < edits[i+1].end {
			return nil, fmt.Errorf("%w: overlapping TOML edit ranges", ErrVerificationFailed)
		}
	}

	buf := make([]byte, len(orig))
	copy(buf, orig)
	for _, ed := range edits {
		if ed.start < 0 || ed.end < ed.start || ed.end > len(buf) {
			return nil, fmt.Errorf("%w: out-of-bounds TOML edit range", ErrVerificationFailed)
		}
		isDelete := ed.replacement == "" && ed.end > ed.start
		touchedEOF := ed.end == len(buf)

		updated := make([]byte, 0, len(buf)-(ed.end-ed.start)+len(ed.replacement))
		updated = append(updated, buf[:ed.start]...)
		updated = append(updated, ed.replacement...)
		updated = append(updated, buf[ed.end:]...)
		buf = updated

		if isDelete {
			buf = collapseBlankLinesAtDeletionBoundary(buf, ed.start, touchedEOF)
		}
	}

	if len(appendBlocks) > 0 {
		var out bytes.Buffer
		out.Write(buf)
		if len(buf) > 0 {
			switch countTrailingLineEndings(buf) {
			case 0:
				out.WriteString(nl)
				out.WriteString(nl)
			case 1:
				out.WriteString(nl)
			}
		}
		for i, blk := range appendBlocks {
			if i > 0 {
				out.WriteString(nl)
			}
			out.WriteString(strings.TrimRight(blk, "\r\n"))
			out.WriteString(nl)
		}
		buf = out.Bytes()
	}

	return buf, nil
}

func countTrailingLineEndings(b []byte) int {
	n := 0
	i := len(b)
	for i > 0 && b[i-1] == '\n' {
		i--
		if i > 0 && b[i-1] == '\r' {
			i--
		}
		n++
	}
	return n
}

func leadingLineEndingLen(b []byte) int {
	if len(b) >= 2 && b[0] == '\r' && b[1] == '\n' {
		return 2
	}
	if len(b) >= 1 && b[0] == '\n' {
		return 1
	}
	return 0
}

func trailingLineEndingLen(b []byte) int {
	if len(b) >= 2 && b[len(b)-2] == '\r' && b[len(b)-1] == '\n' {
		return 2
	}
	if len(b) >= 1 && b[len(b)-1] == '\n' {
		return 1
	}
	return 0
}

// collapseBlankLinesAtDeletionBoundary trims excess blank lines strictly at the
// splice boundary pos of a deleted line span so unrelated formatting and multiline
// strings elsewhere in the file are never modified.
func collapseBlankLinesAtDeletionBoundary(buf []byte, pos int, touchedEOF bool) []byte {
	if pos < 0 || pos > len(buf) {
		return buf
	}
	if pos == 0 {
		for {
			l := leadingLineEndingLen(buf)
			if l == 0 {
				break
			}
			buf = buf[l:]
		}
		return buf
	}

	prevNLs := countTrailingLineEndings(buf[:pos])
	keepAfter := 2 - prevNLs
	if keepAfter < 0 {
		keepAfter = 0
	}

	keepEnd := pos
	for kept := 0; kept < keepAfter && keepEnd < len(buf); kept++ {
		l := leadingLineEndingLen(buf[keepEnd:])
		if l == 0 {
			break
		}
		keepEnd += l
	}
	dropEnd := keepEnd
	for dropEnd < len(buf) {
		l := leadingLineEndingLen(buf[dropEnd:])
		if l == 0 {
			break
		}
		dropEnd += l
	}
	if dropEnd > keepEnd {
		out := make([]byte, 0, len(buf)-(dropEnd-keepEnd))
		out = append(out, buf[:keepEnd]...)
		out = append(out, buf[dropEnd:]...)
		buf = out
	}

	if touchedEOF && keepEnd == len(buf) {
		for countTrailingLineEndings(buf) > 1 {
			l := trailingLineEndingLen(buf)
			if l == 0 {
				break
			}
			buf = buf[:len(buf)-l]
		}
		if len(bytes.Trim(buf, "\r\n")) == 0 {
			return nil
		}
	}
	return buf
}

func verifyTOMLBidirectional(origDoc, afterDoc map[string]any, ops map[string]resolvedTOMLOp) error {
	// 1. All top-level keys other than "mcp_servers" must be zero-diff.
	for k, origVal := range origDoc {
		if k == "mcp_servers" {
			continue
		}
		afterVal, ok := afterDoc[k]
		if !ok || !deepEqualTOML(origVal, afterVal) {
			return fmt.Errorf("%w: non-target top-level TOML key %q changed", ErrVerificationFailed, k)
		}
	}
	for k := range afterDoc {
		if k == "mcp_servers" {
			continue
		}
		if _, ok := origDoc[k]; !ok {
			return fmt.Errorf("%w: unexpected top-level TOML key %q added", ErrVerificationFailed, k)
		}
	}

	origServers, _ := origDoc["mcp_servers"].(map[string]any)
	afterServers, _ := afterDoc["mcp_servers"].(map[string]any)

	// 2. All non-target sibling servers under mcp_servers must be zero-diff.
	for name, origEntry := range origServers {
		if _, targeted := ops[name]; targeted {
			continue
		}
		afterEntry, ok := afterServers[name]
		if !ok || !deepEqualTOML(origEntry, afterEntry) {
			return fmt.Errorf("%w: unselected Codex server %q changed", ErrVerificationFailed, name)
		}
	}
	for name := range afterServers {
		if _, targeted := ops[name]; targeted {
			continue
		}
		if _, ok := origServers[name]; !ok {
			return fmt.Errorf("%w: unexpected Codex server %q added", ErrVerificationFailed, name)
		}
	}

	// 3. Verify every targeted server's desired, deleted, and preserved fields.
	for name, rop := range ops {
		afterRaw, exists := afterServers[name]
		if rop.remove {
			if exists {
				return fmt.Errorf("%w: removed Codex server %q still exists", ErrVerificationFailed, name)
			}
			continue
		}
		if !exists {
			return fmt.Errorf("%w: upserted Codex server %q missing after patch", ErrVerificationFailed, name)
		}
		afterEntry, ok := afterRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: Codex server %q is not a table", ErrVerificationFailed, name)
		}
		var origEntry map[string]any
		if origServers != nil {
			origEntry, _ = origServers[name].(map[string]any)
		}

		for field, wantVal := range rop.desiredFields {
			gotVal, ok := afterEntry[field]
			if !ok || !deepEqualTOML(gotVal, wantVal) {
				return fmt.Errorf("%w: Codex server %q field %q mismatch", ErrVerificationFailed, name, field)
			}
		}
		for field := range rop.deleteFields {
			if _, ok := afterEntry[field]; ok {
				return fmt.Errorf("%w: Codex server %q deleted field %q still present", ErrVerificationFailed, name, field)
			}
		}
		for sub := range rop.deleteSubtables {
			if _, ok := afterEntry[sub]; ok {
				return fmt.Errorf("%w: Codex server %q deleted subtable %q still present", ErrVerificationFailed, name, sub)
			}
		}
		for sub, wantMap := range rop.subtableUpdates {
			gotSub, ok := afterEntry[sub].(map[string]any)
			if !ok || !stringMapEqualsAnyMap(wantMap, gotSub) {
				return fmt.Errorf("%w: Codex server %q subtable %q mismatch", ErrVerificationFailed, name, sub)
			}
		}
		// Preserved fields (e.g., enabled, timeouts, untouched subtables like http_headers) must remain intact.
		for k, origVal := range origEntry {
			if _, touched := rop.desiredFields[k]; touched {
				continue
			}
			if rop.deleteFields[k] || rop.deleteSubtables[k] {
				continue
			}
			if _, touched := rop.subtableUpdates[k]; touched {
				continue
			}
			afterVal, ok := afterEntry[k]
			if !ok || !deepEqualTOML(origVal, afterVal) {
				return fmt.Errorf("%w: Codex server %q preserved field %q was altered or lost", ErrVerificationFailed, name, k)
			}
		}
	}
	return nil
}

func scanTOMLExpressions(data []byte) ([]tomlExpr, error) {
	var p unstable.Parser
	p.KeepComments = true
	p.Reset(data)

	var exprs []tomlExpr
	var currentTable []string

	for p.NextExpression() {
		n := p.Expression()
		switch n.Kind {
		case unstable.Comment:
			start := int(n.Raw.Offset)
			end := start + int(n.Raw.Length)
			exprs = append(exprs, tomlExpr{
				kind:       tomlExprComment,
				lineStart:  findLineStart(data, start),
				lineEnd:    findLineEnd(data, end),
				tokenStart: start,
				tokenEnd:   end,
			})
		case unstable.Table, unstable.ArrayTable:
			keys, firstOff, lastEnd := extractTOMLKeys(n.Key())
			if len(keys) == 0 {
				continue
			}
			openBracket := findPrevByteOnLine(data, firstOff, '[')
			if n.Kind == unstable.ArrayTable && openBracket > 0 && data[openBracket-1] == '[' {
				openBracket--
			}
			closeBracket := findNextByteOnLine(data, lastEnd, ']')
			if closeBracket < 0 {
				return nil, fmt.Errorf("missing closing bracket on TOML table header")
			}
			tokEnd := closeBracket + 1
			if n.Kind == unstable.ArrayTable && tokEnd < len(data) && data[tokEnd] == ']' {
				tokEnd++
			}
			currentTable = append([]string(nil), keys...)
			kind := tomlExprTable
			if n.Kind == unstable.ArrayTable {
				kind = tomlExprArrayTable
			}
			exprs = append(exprs, tomlExpr{
				kind:       kind,
				lineStart:  findLineStart(data, openBracket),
				lineEnd:    findLineEnd(data, tokEnd),
				tokenStart: openBracket,
				tokenEnd:   tokEnd,
				keys:       keys,
				fullPath:   append([]string(nil), keys...),
			})
		case unstable.KeyValue:
			keys, firstOff, lastEnd := extractTOMLKeys(n.Key())
			if len(keys) == 0 {
				continue
			}
			eqPos := findNextByteOnLine(data, lastEnd, '=')
			if eqPos < 0 {
				return nil, fmt.Errorf("missing '=' on TOML key-value")
			}
			valStart := skipHorizontalWS(data, eqPos+1)
			valEnd, err := scanTOMLValueEnd(data, valStart)
			if err != nil {
				return nil, err
			}
			full := make([]string, 0, len(currentTable)+len(keys))
			full = append(full, currentTable...)
			full = append(full, keys...)
			exprs = append(exprs, tomlExpr{
				kind:       tomlExprKeyValue,
				lineStart:  findLineStart(data, firstOff),
				lineEnd:    findLineEnd(data, valEnd),
				tokenStart: firstOff,
				tokenEnd:   valEnd,
				keys:       keys,
				tablePath:  append([]string(nil), currentTable...),
				fullPath:   full,
				valStart:   valStart,
				valEnd:     valEnd,
				valKind:    n.Value().Kind,
			})
		}
	}
	if err := p.Error(); err != nil {
		return nil, err
	}
	return exprs, nil
}

func extractTOMLKeys(it unstable.Iterator) (keys []string, firstOffset int, lastEnd int) {
	first := true
	for it.Next() {
		kn := it.Node()
		// Copy string immediately — never retain references to parser backing buffer.
		keys = append(keys, string(kn.Data))
		off := int(kn.Raw.Offset)
		end := off + int(kn.Raw.Length)
		if first {
			firstOffset = off
			first = false
		}
		lastEnd = end
	}
	return keys, firstOffset, lastEnd
}

func findLineStart(data []byte, pos int) int {
	if pos > len(data) {
		pos = len(data)
	}
	for pos > 0 && data[pos-1] != '\n' {
		pos--
	}
	return pos
}

func findLineEnd(data []byte, pos int) int {
	for pos < len(data) && data[pos] != '\n' {
		pos++
	}
	if pos < len(data) && data[pos] == '\n' {
		pos++
	}
	return pos
}

func findPrevByteOnLine(data []byte, pos int, ch byte) int {
	for i := pos - 1; i >= 0 && data[i] != '\n'; i-- {
		if data[i] == ch {
			return i
		}
	}
	return pos
}

func findNextByteOnLine(data []byte, pos int, ch byte) int {
	for i := pos; i < len(data) && data[i] != '\n' && data[i] != '\r'; i++ {
		if data[i] == ch {
			return i
		}
	}
	return -1
}

func skipHorizontalWS(data []byte, pos int) int {
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t') {
		pos++
	}
	return pos
}

// scanTOMLValueEnd finds the exact end offset (exclusive) of a valid TOML value
// starting at start, supporting multiline strings, basic/literal strings, nested
// arrays (with comments & newlines), nested inline tables, and scalars.
func scanTOMLValueEnd(data []byte, start int) (int, error) {
	if start >= len(data) {
		return start, fmt.Errorf("unexpected EOF scanning TOML value")
	}
	switch data[start] {
	case '"':
		if start+2 < len(data) && data[start+1] == '"' && data[start+2] == '"' {
			return scanTOMLMultilineBasicStringEnd(data, start)
		}
		return scanTOMLBasicStringEnd(data, start)
	case '\'':
		if start+2 < len(data) && data[start+1] == '\'' && data[start+2] == '\'' {
			return scanTOMLMultilineLiteralStringEnd(data, start)
		}
		return scanTOMLLiteralStringEnd(data, start)
	case '[':
		return scanTOMLContainerEnd(data, start, '[', ']')
	case '{':
		return scanTOMLContainerEnd(data, start, '{', '}')
	default:
		i := start
		for i < len(data) && data[i] != '\n' && data[i] != '\r' && data[i] != '#' {
			i++
		}
		for i > start && (data[i-1] == ' ' || data[i-1] == '\t') {
			i--
		}
		return i, nil
	}
}

func scanTOMLBasicStringEnd(data []byte, start int) (int, error) {
	escaped := false
	for i := start + 1; i < len(data); i++ {
		if escaped {
			escaped = false
			continue
		}
		if data[i] == '\\' {
			escaped = true
			continue
		}
		if data[i] == '"' {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("unterminated TOML basic string")
}

func scanTOMLLiteralStringEnd(data []byte, start int) (int, error) {
	for i := start + 1; i < len(data); i++ {
		if data[i] == '\'' {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("unterminated TOML literal string")
}

func scanTOMLMultilineBasicStringEnd(data []byte, start int) (int, error) {
	escaped := false
	for i := start + 3; i < len(data); i++ {
		if escaped {
			escaped = false
			continue
		}
		if data[i] == '\\' {
			escaped = true
			continue
		}
		if data[i] == '"' && i+2 < len(data) && data[i+1] == '"' && data[i+2] == '"' {
			// TOML allows up to 2 extra quotes immediately before closing """.
			end := i + 3
			for extra := 0; extra < 2 && end < len(data) && data[end] == '"'; extra++ {
				end++
			}
			return end, nil
		}
	}
	return 0, fmt.Errorf("unterminated TOML multiline basic string")
}

func scanTOMLMultilineLiteralStringEnd(data []byte, start int) (int, error) {
	for i := start + 3; i < len(data); i++ {
		if data[i] == '\'' && i+2 < len(data) && data[i+1] == '\'' && data[i+2] == '\'' {
			end := i + 3
			for extra := 0; extra < 2 && end < len(data) && data[end] == '\''; extra++ {
				end++
			}
			return end, nil
		}
	}
	return 0, fmt.Errorf("unterminated TOML multiline literal string")
}

func scanTOMLContainerEnd(data []byte, start int, openCh, closeCh byte) (int, error) {
	depth := 0
	for i := start; i < len(data); {
		c := data[i]
		switch {
		case c == '"':
			var end int
			var err error
			if i+2 < len(data) && data[i+1] == '"' && data[i+2] == '"' {
				end, err = scanTOMLMultilineBasicStringEnd(data, i)
			} else {
				end, err = scanTOMLBasicStringEnd(data, i)
			}
			if err != nil {
				return 0, err
			}
			i = end
		case c == '\'':
			var end int
			var err error
			if i+2 < len(data) && data[i+1] == '\'' && data[i+2] == '\'' {
				end, err = scanTOMLMultilineLiteralStringEnd(data, i)
			} else {
				end, err = scanTOMLLiteralStringEnd(data, i)
			}
			if err != nil {
				return 0, err
			}
			i = end
		case c == '#' && openCh == '[':
			for i < len(data) && data[i] != '\n' {
				i++
			}
		case c == openCh:
			depth++
			i++
		case c == closeCh:
			depth--
			i++
			if depth == 0 {
				return i, nil
			}
		default:
			i++
		}
	}
	return 0, fmt.Errorf("unterminated TOML container")
}

func formatTOMLKey(k string) string {
	if isBareTOMLKey(k) {
		return k
	}
	return formatTOMLString(k)
}

func isBareTOMLKey(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// formatTOMLString encodes s as a strict TOML 1.0 basic string, escaping only
// TOML-valid sequences (\", \\, \b, \f, \n, \r, \t, and \uXXXX for control chars).
// Unlike strconv.Quote, it never emits invalid TOML escapes like \a, \v, or \xNN.
func formatTOMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func formatTOMLValue(v any) (string, error) {
	switch tv := v.(type) {
	case string:
		return formatTOMLString(tv), nil
	case bool:
		return strconv.FormatBool(tv), nil
	case int:
		return strconv.Itoa(tv), nil
	case int64:
		return strconv.FormatInt(tv, 10), nil
	case float64:
		return strconv.FormatFloat(tv, 'f', -1, 64), nil
	case []string:
		parts := make([]string, len(tv))
		for i, item := range tv {
			parts[i] = formatTOMLString(item)
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case map[string]string:
		return formatTOMLInlineStringMap(tv), nil
	default:
		return "", fmt.Errorf("unsupported TOML value type %T", v)
	}
}

func formatTOMLInlineStringMap(m map[string]string) string {
	keys := sortedMapKeys(m)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s = %s", formatTOMLKey(k), formatTOMLString(m[k])))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func orderedMissingTOMLFields(desired map[string]any, handled map[string]bool) []string {
	priority := []string{"url", "bearer_token_env_var", "command", "args", "enabled"}
	seen := map[string]bool{}
	var out []string
	for _, p := range priority {
		if _, ok := desired[p]; ok && !handled[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	var rest []string
	for k := range desired {
		if !handled[k] && !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func sortedMapOfMapsKeys(m map[string]map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func stringMapEqualsAnyMap(want map[string]string, got map[string]any) bool {
	if len(want) != len(got) {
		return false
	}
	for k, v := range want {
		gv, ok := got[k]
		if !ok {
			return false
		}
		gs, ok := gv.(string)
		if !ok || gs != v {
			return false
		}
	}
	return true
}

func deepEqualTOML(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	// Normalize []string vs []any (go-toml/v2 unmarshals arrays as []any).
	if sa, ok := toStringSlice(a); ok {
		if sb, ok := toStringSlice(b); ok {
			if len(sa) != len(sb) {
				return false
			}
			for i := range sa {
				if sa[i] != sb[i] {
					return false
				}
			}
			return true
		}
	}
	// Normalize int vs int64.
	if ia, ok := toInt64(a); ok {
		if ib, ok := toInt64(b); ok {
			return ia == ib
		}
	}
	if ma, ok := a.(map[string]any); ok {
		mb, ok := b.(map[string]any)
		if !ok || len(ma) != len(mb) {
			return false
		}
		for k, v := range ma {
			bv, exists := mb[k]
			if !exists || !deepEqualTOML(v, bv) {
				return false
			}
		}
		return true
	}
	if sa, ok := a.([]any); ok {
		sb, ok := b.([]any)
		if !ok || len(sa) != len(sb) {
			return false
		}
		for i := range sa {
			if !deepEqualTOML(sa[i], sb[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

func toStringSlice(v any) ([]string, bool) {
	switch tv := v.(type) {
	case []string:
		return tv, true
	case []any:
		out := make([]string, len(tv))
		for i, item := range tv {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func toInt64(v any) (int64, bool) {
	switch tv := v.(type) {
	case int:
		return int64(tv), true
	case int64:
		return tv, true
	case int32:
		return int64(tv), true
	default:
		return 0, false
	}
}
