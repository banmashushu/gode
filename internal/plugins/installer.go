package plugins

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"gode/internal/secrets"
	"gode/pkg/godeplugin"
)

const (
	installedFilename      = "installed.json"
	maxArchiveBytes        = 100 << 20 // 100 MiB archive cap
	maxExtractedFileBytes  = 100 << 20
	maxTotalExtractedBytes = 256 << 20 // 256 MiB aggregate cap (prevents decompression bombs)
	maxExtractedEntries    = 2000
)

// InstalledRecord persists metadata and granted permissions for one installed plugin.
type InstalledRecord struct {
	WebDigest          string   `json:"webDigest,omitempty"`
	ID                 string   `json:"id"`
	Version            string   `json:"version"`
	RegistryID         string   `json:"registryId,omitempty"`
	SHA256             string   `json:"sha256,omitempty"`
	GrantedPermissions []string `json:"grantedPermissions,omitempty"`
	ExtensionsApproved bool     `json:"extensionsApproved,omitempty"`
	InstalledAt        string   `json:"installedAt"`
}

// InstalledManifest is stored at ~/.config/gode/plugins/installed.json.
type InstalledManifest struct {
	Plugins []InstalledRecord `json:"plugins"`
}

// ExtensionApprovalRequired describes a verified direct archive. No plugin
// was replaced. A retry must pin SHA256 to the archive the user reviewed.
type ExtensionApprovalRequired struct {
	PluginID         string
	Version          string
	SHA256           string
	Permissions      []string
	EditorExtensions []string
}

func (e *ExtensionApprovalRequired) Error() string {
	return fmt.Sprintf("安装扩展插件 %s v%s 前必须明确确认所需权限", e.PluginID, e.Version)
}

// InstallProgress reports live download/verification/extraction status to UI.
type InstallProgress struct {
	PluginID string
	Phase    string // "downloading", "verifying", "extracting", "activating", "done"
	Bytes    int64
	Total    int64
	Message  string
}

// InstallGuard is called after verification, before acquiring the directory
// transaction. No installation lock is held while the UI checks live input.
type InstallGuard func(context.Context, string) error

// Installer safely downloads, SHA-256 verifies, extracts, atomically swaps,
// and rolls back plugins inside UserPluginsDir.
type Installer struct {
	mu      sync.Mutex
	baseDir string
	mgr     *Manager
	HTTP    *http.Client

	// verifyHook is an optional post-extract verification callback (used by tests to verify rollback).
	verifyHook func(stagedDir string, mf godeplugin.Manifest) error
}

// NewInstaller creates an Installer targeting baseDir (default ~/.config/gode/plugins).
func NewInstaller(baseDir string, mgr *Manager) *Installer {
	if baseDir == "" {
		baseDir = DefaultUserPluginsDir()
	}
	return &Installer{
		baseDir: baseDir,
		mgr:     mgr,
		HTTP: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 20 * time.Second,
			},
			Timeout:       5 * time.Minute,
			CheckRedirect: stripAuthOnCrossOriginRedirect,
		},
	}
}

func loadInstalledManifest(baseDir string) InstalledManifest {
	im, _ := readInstalledManifest(baseDir)
	return im
}

// A writer must not replace corrupt or temporarily inaccessible metadata
// with a new manifest containing just the package being installed.
func readInstalledManifest(baseDir string) (InstalledManifest, error) {
	if baseDir == "" {
		return InstalledManifest{}, nil
	}
	data, err := os.ReadFile(filepath.Join(baseDir, installedFilename))
	if errors.Is(err, os.ErrNotExist) {
		return InstalledManifest{}, nil
	}
	if err != nil {
		return InstalledManifest{}, err
	}
	var m InstalledManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return InstalledManifest{}, fmt.Errorf("invalid installed.json: %w", err)
	}
	return m, nil
}

func loadInstalledRecords(baseDir string) map[string]InstalledRecord {
	out := make(map[string]InstalledRecord)
	for _, r := range loadInstalledManifest(baseDir).Plugins {
		out[r.ID] = r
	}
	return out
}

// LoadInstalled reads ~/.config/gode/plugins/installed.json (returning empty manifest if absent).
func (ins *Installer) LoadInstalled() InstalledManifest {
	if ins == nil {
		return InstalledManifest{}
	}
	return loadInstalledManifest(ins.baseDir)
}

func (ins *Installer) saveInstalled(m InstalledManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(ins.baseDir, installedFilename), b, 0o644)
}

// RequiredPermissions recomputes the approval delta at action time rather
// than trusting a stale registry listing from a previous scan or window.
func (ins *Installer) RequiredPermissions(id string, requested []string) []string {
	added, _ := ins.PermissionReview(id, requested)
	return added
}

// PermissionReview reads the same installation record for the upgrade
// label and delta, including a previous v1 install without v2 approval.
func (ins *Installer) PermissionReview(id string, requested []string) ([]string, bool) {
	rec, installed := loadInstalledRecords(ins.baseDir)[id]
	have := rec.GrantedPermissions
	if !rec.ExtensionsApproved {
		have = slices.DeleteFunc(slices.Clone(have), isExtensionPermission)
	}
	return PermissionDiff(have, requested), installed
}

// CompatibilityReport describes whether a marketplace version can run on this
// host and lists the concrete reasons when it is incompatible.
type CompatibilityReport struct {
	Status              string
	ProtocolMismatch    bool
	RequiredProtocol    int
	HostProtocol        int
	VersionMismatch     bool
	RequiredGodeVersion string
	CurrentGodeVersion  string
	MissingPlatform     bool
	Platform            string
	MissingCapabilities []string
}

func (m *Manager) CompatibilityReport(ver RegistryVersion) CompatibilityReport {
	rep := CompatibilityReport{
		HostProtocol: godeplugin.ProtocolVersion,
		Platform:     PlatformKey(runtime.GOOS, runtime.GOARCH),
	}
	if ver.ProtocolVersion != 0 && ver.ProtocolVersion != godeplugin.ProtocolVersion {
		rep.ProtocolMismatch = true
		rep.RequiredProtocol = ver.ProtocolVersion
	}
	if m.cfgProvider != nil {
		cur := m.cfgProvider.GodeVersion()
		if !VersionSatisfies(cur, ver.MinGodeVersion) {
			rep.VersionMismatch = true
			rep.RequiredGodeVersion = ver.MinGodeVersion
			rep.CurrentGodeVersion = cur
		}
	}
	if _, ok := ver.ArtifactForPlatform("", ""); !ok {
		rep.MissingPlatform = true
	}
	if rep.ProtocolMismatch || rep.VersionMismatch || rep.MissingPlatform {
		rep.Status = "unsupported"
		return rep
	}
	if ver.CapabilityProfile == nil {
		rep.Status = "unspecified"
		return rep
	}
	rep.Status = ver.CapabilityProfile.Compatibility(m.hostCapabilities)
	if rep.Status == "unsupported" || rep.Status == "partial" {
		missingSet := make(map[string]bool)
		for _, prov := range ver.CapabilityProfile.Providers {
			supported := false
			for _, alt := range prov.Alternatives {
				if len(alt) > 0 && !slices.ContainsFunc(alt, func(c string) bool { return !godeplugin.ValidCapability(c) || !slices.Contains(m.hostCapabilities, c) }) {
					supported = true
					break
				}
			}
			if !supported && len(prov.Alternatives) > 0 {
				for _, c := range prov.Alternatives[0] {
					if !slices.Contains(m.hostCapabilities, c) && !missingSet[c] {
						missingSet[c] = true
						rep.MissingCapabilities = append(rep.MissingCapabilities, c)
					}
				}
			}
		}
		slices.Sort(rep.MissingCapabilities)
	}
	return rep
}

func (m *Manager) Compatibility(ver RegistryVersion) string {
	return m.CompatibilityReport(ver).Status
}

// InstallFromRegistry downloads, SHA-256 verifies, safely extracts, and hot-activates
// a plugin version from a MarketplaceEntry.
func (ins *Installer) InstallFromRegistry(
	ctx context.Context,
	entry MarketplaceEntry,
	ver RegistryVersion,
	grantedPerms []string,
	currentGodeVersion string,
	onProgress func(InstallProgress),
	guards ...InstallGuard,
) (InstalledRecord, error) {
	if ver.ProtocolVersion != 0 && ver.ProtocolVersion != godeplugin.ProtocolVersion {
		return InstalledRecord{}, fmt.Errorf("插件协议版本 v%d 不兼容当前 Gode（仅支持 v%d）", ver.ProtocolVersion, godeplugin.ProtocolVersion)
	}
	if !VersionSatisfies(currentGodeVersion, ver.MinGodeVersion) {
		return InstalledRecord{}, fmt.Errorf("插件 %s %s 需要 Gode %s 或更高版本（当前 %s）", entry.Plugin.ID, ver.Version, ver.MinGodeVersion, currentGodeVersion)
	}
	art, ok := ver.ArtifactForPlatform(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return InstalledRecord{}, fmt.Errorf("插件 %s %s 没有适配当前平台 (%s) 的安装包", entry.Plugin.ID, ver.Version, PlatformKey(runtime.GOOS, runtime.GOARCH))
	}
	if strings.TrimSpace(art.SHA256) == "" {
		return InstalledRecord{}, fmt.Errorf("插件 %s %s 缺少 SHA-256 校验摘要，已拒绝安装", entry.Plugin.ID, ver.Version)
	}
	if ins.mgr != nil && ver.CapabilityProfile != nil && ver.CapabilityProfile.Compatibility(ins.mgr.hostCapabilities) == "unsupported" {
		return InstalledRecord{}, ErrDevelopmentCompatibility
	}
	return ins.installArchive(ctx, installRequest{
		Guards:            guards,
		CapabilityProfile: ver.CapabilityProfile,
		ExpectedID:        entry.Plugin.ID,
		ExpectedVersion:   ver.Version,
		RegistryID:        entry.RegistryID,
		RegistryURL:       entry.RegistryURL,
		FromRegistry:      true,
		RegistryPerms:     slices.Clone(ver.Permissions),
		GodeVersion:       currentGodeVersion,
		ArchiveURL:        art.URL,
		ExpectedSHA256:    art.SHA256,
		TokenRef:          entry.RegistryTokenRef,
		GrantedPerms:      slices.Clone(grantedPerms),
		OnProgress:        onProgress,
	})
}

// InstallFromURL installs a plugin directly from an archive URL (with optional expectedSHA256).
// Extensions require explicit grants. Pass a non-nil empty slice to approve
// an extension that requests no permissions.
func (ins *Installer) InstallFromURL(
	ctx context.Context,
	archiveURL, expectedSHA256, tokenRef string,
	grantedPerms []string,
	onProgress func(InstallProgress),
	guards ...InstallGuard,
) (InstalledRecord, error) {
	var godeVersion string
	if ins.mgr != nil && ins.mgr.cfgProvider != nil {
		godeVersion = ins.mgr.cfgProvider.GodeVersion()
	}
	return ins.installArchive(ctx, installRequest{
		Guards:         guards,
		GodeVersion:    godeVersion,
		RegistryID:     "direct-url",
		RegistryURL:    archiveURL,
		ArchiveURL:     archiveURL,
		ExpectedSHA256: expectedSHA256,
		TokenRef:       tokenRef,
		GrantedPerms:   slices.Clone(grantedPerms),
		OnProgress:     onProgress,
	})
}

type installRequest struct {
	Guards            []InstallGuard
	CapabilityProfile *godeplugin.CapabilityProfile
	ExpectedID        string
	ExpectedVersion   string
	RegistryID        string
	RegistryURL       string
	FromRegistry      bool
	RegistryPerms     []string
	GodeVersion       string
	ArchiveURL        string
	ExpectedSHA256    string
	TokenRef          string
	GrantedPerms      []string
	OnProgress        func(InstallProgress)
}

func manifestEditorExtensions(mf godeplugin.Manifest) []string {
	var out []string
	seen := make(map[string]bool)
	for _, ed := range mf.Contributes.Editors {
		for _, ext := range ed.Extensions {
			norm := strings.ToLower(strings.TrimSpace(ext))
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func (req installRequest) approvedPermissions(mf godeplugin.Manifest, digest string) ([]string, error) {
	if mf.Contributes.HasExtensions() {
		if !req.FromRegistry && req.GrantedPerms == nil {
			return nil, &ExtensionApprovalRequired{
				PluginID: mf.ID, Version: mf.Version, SHA256: digest,
				Permissions:      slices.Clone(mf.Permissions),
				EditorExtensions: manifestEditorExtensions(mf),
			}
		}
		for _, perm := range mf.Permissions {
			if req.FromRegistry && !slices.Contains(req.RegistryPerms, perm) {
				return nil, fmt.Errorf("插件包声明了市场未列出的权限 (%s)，已拒绝安装", perm)
			}
			if !slices.Contains(req.GrantedPerms, perm) {
				return nil, fmt.Errorf("插件包声明了未经授权的权限 (%s)，已拒绝安装", perm)
			}
		}
		// Every declaration was approved. Do not persist additional grants.
		return slices.Clone(mf.Permissions), nil
	}
	if req.FromRegistry || req.GrantedPerms != nil {
		if extra := PermissionDiff(req.GrantedPerms, mf.Permissions); len(extra) > 0 {
			return nil, fmt.Errorf("插件包声明了未经授权的额外权限 (%s)，已拒绝安装", strings.Join(extra, ", "))
		}
	}
	return slices.Clone(mf.Permissions), nil
}

func (ins *Installer) installArchive(ctx context.Context, req installRequest) (InstalledRecord, error) {
	ins.mu.Lock()
	defer ins.mu.Unlock()

	if ins.baseDir == "" {
		return InstalledRecord{}, errors.New("plugin install directory is not configured")
	}
	if err := os.MkdirAll(ins.baseDir, 0o755); err != nil {
		return InstalledRecord{}, err
	}
	// The approved delta belongs to one installed version. Pin it before
	// the download, even for a direct archive whose ID is not known yet.
	initial, err := readInstalledManifest(ins.baseDir)
	if err != nil {
		return InstalledRecord{}, err
	}

	emit := func(phase, msg string, bytes, total int64) {
		if req.OnProgress != nil {
			req.OnProgress(InstallProgress{
				PluginID: req.ExpectedID,
				Phase:    phase,
				Bytes:    bytes,
				Total:    total,
				Message:  msg,
			})
		}
	}

	stagingRoot := filepath.Join(ins.baseDir, ".staging", randomHex(8))
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return InstalledRecord{}, err
	}
	defer os.RemoveAll(stagingRoot)

	archivePath := filepath.Join(stagingRoot, "archive"+detectArchiveExt(req.ArchiveURL))
	emit("downloading", "正在下载插件安装包...", 0, 0)
	actualSHA, err := ins.downloadAndHash(ctx, req.RegistryURL, req.ArchiveURL, req.TokenRef, archivePath, func(written, total int64) {
		emit("downloading", "正在下载插件安装包...", written, total)
	})
	if err != nil {
		return InstalledRecord{}, fmt.Errorf("下载插件失败: %w", err)
	}

	emit("verifying", "正在校验 SHA-256 摘要...", 0, 0)
	wantSHA := strings.ToLower(strings.TrimSpace(req.ExpectedSHA256))
	if wantSHA != "" && actualSHA != wantSHA {
		return InstalledRecord{}, fmt.Errorf("SHA-256 校验失败：期望 %s，实际 %s（文件可能被篡改或下载损坏）", wantSHA, actualSHA)
	}

	extractDir := filepath.Join(stagingRoot, "extracted")
	emit("extracting", "正在安全解压插件...", 0, 0)
	if err := extractArchiveSafe(archivePath, extractDir); err != nil {
		return InstalledRecord{}, fmt.Errorf("解压插件失败: %w", err)
	}

	pluginRoot, err := locateManifestRoot(extractDir)
	if err != nil {
		return InstalledRecord{}, err
	}
	mf, err := LoadManifest(pluginRoot)
	if err != nil {
		return InstalledRecord{}, err
	}
	if req.FromRegistry && mf.Contributes.HasExtensions() && (req.ExpectedID == "" || req.ExpectedVersion == "") {
		return InstalledRecord{}, errors.New("插件市场未声明扩展插件的 ID 或版本")
	}
	if req.ExpectedID != "" && mf.ID != req.ExpectedID {
		return InstalledRecord{}, fmt.Errorf("插件清单 ID (%s) 与市场声明 (%s) 不一致", mf.ID, req.ExpectedID)
	}
	if req.ExpectedVersion != "" && mf.Version != req.ExpectedVersion {
		return InstalledRecord{}, fmt.Errorf("插件清单版本 (%s) 与市场声明 (%s) 不一致", mf.Version, req.ExpectedVersion)
	}
	if mf.Runtime.Kind == "stdio-rpc" {
		entryPath, err := ResolveEntry(mf, pluginRoot, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return InstalledRecord{}, err
		}
		if runtime.GOOS != "windows" {
			_ = os.Chmod(entryPath, 0o755)
		}
	}
	webDigest, err := extensionPackageDigest(mf, pluginRoot, req.GodeVersion)
	if err != nil {
		return InstalledRecord{}, err
	}
	profile := mf.CapabilityProfile()
	if req.CapabilityProfile != nil && !reflect.DeepEqual(profile, req.CapabilityProfile) {
		return InstalledRecord{}, errors.New("插件能力摘要与安装包不符")
	}
	if ins.mgr != nil && len(ins.mgr.hostCapabilities) > 0 && profile.Compatibility(ins.mgr.hostCapabilities) == "unsupported" {
		return InstalledRecord{}, ErrDevelopmentCompatibility
	}
	if !req.FromRegistry && !mf.Contributes.HasExtensions() {
		if old, ok := loadInstalledRecords(ins.baseDir)[mf.ID]; ok {
			if len(PermissionDiff(old.GrantedPermissions, mf.Permissions)) > 0 && req.GrantedPerms == nil {
				return InstalledRecord{}, &ExtensionApprovalRequired{PluginID: mf.ID, Version: mf.Version, SHA256: actualSHA, Permissions: slices.Clone(mf.Permissions)}
			}
			if req.GrantedPerms != nil && len(PermissionDiff(req.GrantedPerms, mf.Permissions)) > 0 {
				return InstalledRecord{}, errors.New("更新包含未授权的权限")
			}
		}
	}
	perms, err := req.approvedPermissions(mf, actualSHA)
	if err != nil {
		return InstalledRecord{}, err
	}

	if ins.verifyHook != nil {
		if err := ins.verifyHook(pluginRoot, mf); err != nil {
			return InstalledRecord{}, err
		}
	}

	expected := initial.record(mf.ID)
	if !reflect.DeepEqual(expected, ins.LoadInstalled().record(mf.ID)) {
		return InstalledRecord{}, ErrInstallationChanged
	}
	for _, guard := range req.Guards {
		if guard != nil {
			if err := guard(ctx, mf.ID); err != nil {
				return InstalledRecord{}, err
			}
		}
	}
	emit("activating", "正在安装并热激活插件...", 0, 0)
	rec := InstalledRecord{
		WebDigest:          webDigest,
		ID:                 mf.ID,
		Version:            mf.Version,
		RegistryID:         req.RegistryID,
		SHA256:             actualSHA,
		GrantedPermissions: perms,
		ExtensionsApproved: mf.Contributes.HasExtensions(),
		InstalledAt:        time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := ins.replacePackage(ctx, pluginRoot, mf, req.GodeVersion, rec, expected); err != nil {
		return InstalledRecord{}, err
	}
	emit("done", fmt.Sprintf("插件 %s v%s 已安装就绪", mf.Name, mf.Version), 0, 0)
	return rec, nil
}

func (ins *Installer) replacePackage(ctx context.Context, pluginRoot string, mf godeplugin.Manifest, godeVersion string, rec, expected InstalledRecord) error {
	im, release, err := ins.beginChange(ctx, mf.ID, &expected)
	if err != nil {
		return err
	}
	defer release()

	targetDir := filepath.Join(ins.baseDir, mf.ID)
	backupDir := filepath.Join(ins.baseDir, ".backup-"+mf.ID+"-"+randomHex(4))
	hadBackup := false
	if _, err := os.Stat(targetDir); err == nil {
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("备份旧版本插件失败: %w", err)
		}
		hadBackup = true
	}

	if err := os.Rename(pluginRoot, targetDir); err != nil {
		if hadBackup {
			_ = os.Rename(backupDir, targetDir)
		}
		return fmt.Errorf("安装插件目录失败: %w", err)
	}

	// The approved declarations must still match at the final location.
	installed, err := LoadManifest(targetDir)
	if err == nil && (rec.ExtensionsApproved || installed.Contributes.HasExtensions()) && !reflect.DeepEqual(installed, mf) {
		err = errors.New("安装期间插件清单发生变化")
	}
	if err == nil {
		var hash string
		hash, err = extensionPackageDigest(installed, targetDir, godeVersion)
		if err == nil && hash != rec.WebDigest {
			err = errors.New("安装期间页面资源发生变化")
		}
	}
	if err != nil {
		_ = os.RemoveAll(targetDir)
		if hadBackup {
			_ = os.Rename(backupDir, targetDir)
		}
		return fmt.Errorf("安装后校验失败，已自动回滚: %w", err)
	}

	updated := false
	for i := range im.Plugins {
		if im.Plugins[i].ID == rec.ID {
			im.Plugins[i] = rec
			updated = true
			break
		}
	}
	if !updated {
		im.Plugins = append(im.Plugins, rec)
	}
	if err := ins.saveInstalled(im); err != nil {
		_ = os.RemoveAll(targetDir)
		if hadBackup {
			_ = os.Rename(backupDir, targetDir)
		}
		return fmt.Errorf("写入已安装清单失败，已回滚: %w", err)
	}

	if hadBackup {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// Uninstall stops a running plugin, deletes its directory under UserPluginsDir,
// removes it from installed.json, and reloads Manager.
func (ins *Installer) Uninstall(pluginID string) error {
	ins.mu.Lock()
	defer ins.mu.Unlock()

	pluginID = strings.TrimSpace(pluginID)
	if !pluginIDRe.MatchString(pluginID) {
		return fmt.Errorf("invalid plugin ID %q", pluginID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	im, release, err := ins.beginChange(ctx, pluginID, nil)
	if err != nil {
		return err
	}
	defer release()
	targetDir := filepath.Join(ins.baseDir, pluginID)
	backup := filepath.Join(ins.baseDir, ".uninstall-"+randomHex(8))
	moved := false
	if err := os.Rename(targetDir, backup); err == nil {
		moved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kept := im.Plugins[:0]
	for _, r := range im.Plugins {
		if r.ID != pluginID {
			kept = append(kept, r)
		}
	}
	im.Plugins = kept
	if err := ins.saveInstalled(im); err != nil {
		if moved {
			return errors.Join(err, os.Rename(backup, targetDir))
		}
		return err
	}
	if moved {
		return os.RemoveAll(backup)
	}
	return nil
}

func (ins *Installer) downloadAndHash(ctx context.Context, registryURL, rawURL, tokenRef, dstPath string, onChunk func(written, total int64)) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	var src io.ReadCloser
	var total int64

	if isLocalSourceURL(rawURL) {
		if registryURL != "" && !isLocalSourceURL(registryURL) {
			return "", errors.New("refusing local file artifact from remote registry")
		}
		p, err := fileURLToPath(rawURL)
		if err != nil {
			return "", err
		}
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		if info, err := f.Stat(); err == nil {
			total = info.Size()
		}
		src = f
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(tokenRef) != "" && shouldSendBearerToken(registryURL, rawURL) {
			if tok, err := secrets.Resolve(secrets.ServicePlugins, tokenRef); err == nil && tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
		}
		resp, err := ins.HTTP.Do(req)
		if err != nil {
			return "", err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		total = resp.ContentLength
		src = resp.Body
	}
	defer src.Close()

	out, err := os.Create(dstPath)
	if err != nil {
		return "", err
	}
	defer out.Close()

	h := sha256.New()
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			written += int64(n)
			if written > maxArchiveBytes {
				return "", fmt.Errorf("插件安装包超过 %d MiB 上限", maxArchiveBytes>>20)
			}
			if _, werr := out.Write(buf[:n]); werr != nil {
				return "", werr
			}
			_, _ = h.Write(buf[:n])
			if onChunk != nil {
				onChunk(written, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func detectArchiveExt(rawURL string) string {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if idx := strings.IndexByte(lower, '?'); idx >= 0 {
		lower = lower[:idx]
	}
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return ".zip"
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return ".tar.gz"
	default:
		return ".tar.gz"
	}
}

func extractArchiveSafe(archivePath, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	if strings.HasSuffix(strings.ToLower(archivePath), ".zip") {
		return extractZipSafe(archivePath, dstDir)
	}
	return extractTarGzSafe(archivePath, dstDir)
}

func safeJoinExtract(dstDir, name string) (string, error) {
	cleaned := filepath.Clean(strings.ReplaceAll(name, "\\", "/"))
	if cleaned == "." || cleaned == "" {
		return dstDir, nil
	}
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "../") {
		return "", fmt.Errorf("unsafe archive path %q (path traversal rejected)", name)
	}
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return "", err
	}
	target := filepath.Clean(filepath.Join(absDst, cleaned))
	if target != absDst && !strings.HasPrefix(target, absDst+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive path %q escapes destination", name)
	}
	return target, nil
}

func extractTarGzSafe(archivePath, dstDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	count := 0
	var totalExtracted int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		count++
		if count > maxExtractedEntries {
			return errors.New("archive exceeds maximum entry count")
		}
		target, err := safeJoinExtract(dstDir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size > maxExtractedFileBytes {
				return fmt.Errorf("archive entry %q exceeds file size limit", hdr.Name)
			}
			remaining := maxTotalExtractedBytes - totalExtracted
			if remaining <= 0 {
				return errors.New("archive exceeds total extracted size limit")
			}
			limit := min(int64(maxExtractedFileBytes), remaining)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := (os.FileMode(hdr.Mode) & 0o755) | 0o600
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, cerr := io.Copy(out, io.LimitReader(tr, limit+1))
			_ = out.Close()
			if cerr != nil {
				return cerr
			}
			if n > limit {
				return fmt.Errorf("archive entry %q exceeds extracted size limit", hdr.Name)
			}
			totalExtracted += n
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive contains disallowed link entry %q", hdr.Name)
		}
	}
}

func extractZipSafe(archivePath, dstDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	if len(zr.File) > maxExtractedEntries {
		return errors.New("zip exceeds maximum entry count")
	}
	var totalExtracted int64
	for _, zf := range zr.File {
		if zf.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("zip contains disallowed symlink %q", zf.Name)
		}
		target, err := safeJoinExtract(dstDir, zf.Name)
		if err != nil {
			return err
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		remaining := maxTotalExtractedBytes - totalExtracted
		if remaining <= 0 {
			return errors.New("zip exceeds total extracted size limit")
		}
		limit := min(int64(maxExtractedFileBytes), remaining)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		mode := (zf.Mode() & 0o755) | 0o600
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			_ = rc.Close()
			return err
		}
		n, cerr := io.Copy(out, io.LimitReader(rc, limit+1))
		_ = out.Close()
		_ = rc.Close()
		if cerr != nil {
			return cerr
		}
		if n > limit {
			return fmt.Errorf("zip entry %q exceeds extracted size limit", zf.Name)
		}
		totalExtracted += n
	}
	return nil
}

// locateManifestRoot finds gode-plugin.json either directly in extractDir or inside a single top-level folder.
func locateManifestRoot(extractDir string) (string, error) {
	if _, err := os.Stat(filepath.Join(extractDir, ManifestFilename)); err == nil {
		return extractDir, nil
	}
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "__MACOSX" {
			dirs = append(dirs, filepath.Join(extractDir, e.Name()))
		}
	}
	if len(dirs) == 1 {
		if _, err := os.Stat(filepath.Join(dirs[0], ManifestFilename)); err == nil {
			return dirs[0], nil
		}
	}
	return "", fmt.Errorf("插件压缩包根目录缺少 %s", ManifestFilename)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
