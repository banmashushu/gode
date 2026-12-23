package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gode/internal/dap"
	"gode/internal/engine"
	"gode/internal/fsident"
	"gode/internal/gotools"
)

// ToolParentSymlink records one symlink component encountered along a target
// path's parent directory chain inside its workspace root at intent creation
// time so redirecting an in-root parent symlink during approval wait is caught.
type ToolParentSymlink struct {
	LinkPath       string      // canonical path to the symlink entry itself inside the root
	ReadlinkTarget string      // os.Readlink value at capture time
	ResolvedTarget string      // canonical resolved target directory at capture time
	TargetInfo     os.FileInfo // os.Stat baseline of the resolved target directory
}

// ToolParentDir records one real (non-symlink) parent directory along a target
// path's parent chain inside its workspace root so swapping a real directory
// with a symlink or a different directory during approval wait is caught.
type ToolParentDir struct {
	DirPath string      // canonical path to the directory inside the root
	DirInfo os.FileInfo // os.Lstat baseline of the directory
}

// ToolTargetIntent binds one concrete affected path of a non-Git mutating tool
// to its resolved execution path, canonical physical path, frozen workspace
// RootIdentity, role/existence preconditions, open document origin, and in-root
// parent directory/symlink chain captured ONCE at intent creation time.
type ToolTargetIntent struct {
	RawPath           string                        // original path or root selector argument
	AbsPath           string                        // resolved absolute path under Root.RawDir for Engine execution
	CanonPath         string                        // canonical resolved physical path inside Root.CanonDir
	Root              engine.RootIdentity           // frozen physical + Git-admin workspace root identity
	ParentSymlinks    []ToolParentSymlink           // symlinks encountered along parent chain inside Root
	ParentDirs        []ToolParentDir               // real parent directories encountered inside Root
	Role              ToolTargetRole                // edit, save, create, delete, rename source/dest, command
	ExpectedExistence ToolTargetExistence           // may-exist, must-exist, or must-not-exist
	IsRootTarget      bool                          // true when target is the workspace root directory itself
	PreserveLeaf      bool                          // true for create/delete/rename where a leaf symlink itself is operated on
	LeafExisted       bool                          // true when leaf existed via os.Lstat at capture time
	LeafIsDir         bool                          // true when existing leaf was a directory at capture time
	LeafInfo          os.FileInfo                   // os.Lstat baseline when leaf existed at capture time
	LeafDirInfo       os.FileInfo                   // os.Lstat baseline when leaf was an existing non-symlink directory
	LeafIsSymlink     bool                          // true when leaf itself was a symlink at capture time
	LeafLinkPath      string                        // canonical path to the leaf symlink itself (when LeafIsSymlink)
	LeafReadlink      string                        // os.Readlink of leaf symlink at capture time
	LeafResolved      string                        // EvalSymlinks target of leaf symlink (when !PreserveLeaf)
	HasSourcePrecond  bool                          // true when SourcePrecond was captured for delete/rename source
	SourcePrecond     engine.FileSourcePrecondition // immutable Lstat/SameFile/Readlink precondition for delete/rename source
	HasDestPrecond    bool                          // true when DestPrecond was captured for create/rename destination
	DestPrecond       engine.FileDestPrecondition   // immutable absence/root precondition for create/rename destination
	OpenDocPath       string                        // open editor buffer path verified at capture time (if any)
	HasOpenDocOrigin  bool                          // true when an open editor Document existed at capture time
	OpenDocOrigin     engine.DocumentOrigin         // immutable DocumentOrigin captured at intent creation time
}

// ToolTargetSpec describes one target path and its explicit role/existence
// contract when building a ToolWriteIntent.
type ToolTargetSpec struct {
	RawPath           string
	Role              ToolTargetRole
	ExpectedExistence ToolTargetExistence
	PreserveLeaf      bool
	IsRootDir         bool
	AllowNonWorkspace bool // true ONLY for explicit non-workspace roles (e.g. git_create_worktree target dir)
}

// ToolWriteIntent is the immutable execution intent constructed ONCE before
// beforeToolWrite, approval display/category lookup, and execution for non-Git
// mutating tools (editor_edit, editor_save, workspace_create_file,
// workspace_delete_path, workspace_rename_path, lsp_format, lsp_rename,
// lsp_apply_code_action, debug_toggle_breakpoint, go_*, debug_launch,
// git_commit, run_command, etc.).
type ToolWriteIntent struct {
	Operation   string
	Scope       ScopeBinding
	Targets     []ToolTargetIntent
	TargetRoots []engine.RootIdentity
	ApprovalID  string
}

// ResolvedWritePaths returns the deduplicated absolute write paths bound by
// this intent for beforeToolWrite and TurnGuard.CheckWrite checks.
func (intent *ToolWriteIntent) ResolvedWritePaths() []string {
	if intent == nil || len(intent.Targets) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(intent.Targets))
	out := make([]string, 0, len(intent.Targets))
	for _, t := range intent.Targets {
		p := t.AbsPath
		if isEmptyFSPath(p) {
			p = t.Root.RawDir
		}
		if isEmptyFSPath(p) {
			continue
		}
		key := canonicalSchedulePath(p)
		if key == "" {
			key = p
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	return out
}

// TargetPath returns the resolved execution path for target index idx, falling
// back to fallback when intent is nil or idx is out of range.
func (intent *ToolWriteIntent) TargetPath(idx int, fallback string) string {
	if intent == nil || idx < 0 || idx >= len(intent.Targets) {
		return fallback
	}
	if !isEmptyFSPath(intent.Targets[idx].AbsPath) {
		return intent.Targets[idx].AbsPath
	}
	return fallback
}

// TargetRootDir returns the verified workspace root directory for target index
// idx, falling back to fallback when intent is nil or idx is out of range.
func (intent *ToolWriteIntent) TargetRootDir(idx int, fallback string) string {
	if intent == nil || idx < 0 || idx >= len(intent.Targets) {
		return fallback
	}
	if intent.Targets[idx].Root.Active && !isEmptyFSPath(intent.Targets[idx].Root.RawDir) {
		return intent.Targets[idx].Root.RawDir
	}
	return fallback
}

func isLocalWithin(baseCanon, targetCanon string) bool {
	if isEmptyFSPath(baseCanon) || isEmptyFSPath(targetCanon) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(baseCanon), filepath.Clean(targetCanon))
	if err != nil {
		return false
	}
	return rel == "." || filepath.IsLocal(rel)
}

func stripLeadingDotSlashRaw(slash string) string {
	for strings.HasPrefix(slash, "./") {
		slash = slash[2:]
	}
	return slash
}

func stripRootPrefixRaw(rawAbs, rootDir string) (string, bool) {
	if isEmptyFSPath(rawAbs) || isEmptyFSPath(rootDir) {
		return "", false
	}
	cleanRoot := filepath.Clean(rootDir)
	if !containsDotDot(rawAbs) {
		cleanAbs := filepath.Clean(rawAbs)
		if cleanAbs == cleanRoot {
			return "", true
		}
		sep := string(filepath.Separator)
		prefix := cleanRoot
		if !strings.HasSuffix(prefix, sep) {
			prefix += sep
		}
		if strings.HasPrefix(cleanAbs, prefix) {
			return cleanAbs[len(prefix):], true
		}
		return "", false
	}
	if rawAbs == cleanRoot || rawAbs == rootDir {
		return "", true
	}
	for _, base := range []string{rootDir, cleanRoot} {
		if base == "" {
			continue
		}
		sep := string(filepath.Separator)
		prefix := base
		if !strings.HasSuffix(prefix, sep) {
			prefix += sep
		}
		if strings.HasPrefix(rawAbs, prefix) {
			return rawAbs[len(prefix):], true
		}
		slashBase := filepath.ToSlash(base)
		if !strings.HasSuffix(slashBase, "/") {
			slashBase += "/"
		}
		rawSlash := filepath.ToSlash(rawAbs)
		if strings.HasPrefix(rawSlash, slashBase) {
			return filepath.FromSlash(rawSlash[len(slashBase):]), true
		}
	}
	return "", false
}

func splitRelComponents(rawRel string) []string {
	slash := filepath.ToSlash(rawRel)
	parts := strings.Split(slash, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		out = append(out, p)
	}
	return out
}

func resolveRawRelWithinRoot(eng *engine.Engine, root engine.RootIdentity, rawPath string) (string, error) {
	if filepath.IsAbs(rawPath) {
		if rel, ok := stripRootPrefixRaw(rawPath, root.RawDir); ok {
			return rel, nil
		}
		if rel, ok := stripRootPrefixRaw(rawPath, root.CanonDir); ok {
			return rel, nil
		}
		canon := canonicalSchedulePath(rawPath)
		if isEmptyFSPath(canon) {
			return "", fmt.Errorf("cannot resolve target path %q physically", rawPath)
		}
		rel, err := filepath.Rel(root.CanonDir, canon)
		if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
			return "", fmt.Errorf("target path %q resolves outside workspace root %q", rawPath, root.RootID)
		}
		if rel == "." {
			return "", nil
		}
		return rel, nil
	}
	slash := stripLeadingDotSlashRaw(filepath.ToSlash(rawPath))
	if eng != nil && eng.IsMultiRoot() && root.RootID != "" {
		if slash == root.RootID || slash == root.RootID+"/" {
			return "", nil
		}
		if strings.HasPrefix(slash, root.RootID+"/") {
			return filepath.FromSlash(strings.TrimPrefix(slash, root.RootID+"/")), nil
		}
	}
	return filepath.FromSlash(slash), nil
}

func walkTargetInRoot(eng *engine.Engine, root engine.RootIdentity, rawPath, rawRel string, preserveLeaf bool) (ToolTargetIntent, error) {
	comps := splitRelComponents(rawRel)
	if len(comps) == 0 {
		return ToolTargetIntent{
			RawPath:      rawPath,
			AbsPath:      root.RawDir,
			CanonPath:    root.CanonDir,
			Root:         root,
			IsRootTarget: true,
			PreserveLeaf: preserveLeaf,
		}, nil
	}

	var parentSymlinks []ToolParentSymlink
	var parentDirs []ToolParentDir
	cur := root.CanonDir
	parentMissing := false

	walkDirComps := func(dirComps []string) error {
		for _, comp := range dirComps {
			if comp == ".." {
				if parentMissing {
					return fmt.Errorf("target path %q traverses '..' through non-existent directory", rawPath)
				}
				next := filepath.Dir(cur)
				if !isLocalWithin(root.CanonDir, next) {
					return fmt.Errorf("target path %q escapes workspace root %q", rawPath, root.RootID)
				}
				cur = next
				continue
			}
			if parentMissing {
				cur = filepath.Join(cur, comp)
				continue
			}
			cand := filepath.Join(cur, comp)
			linfo, lErr := fsident.Lstat(cand)
			if errors.Is(lErr, os.ErrNotExist) {
				parentMissing = true
				cur = cand
				continue
			}
			if lErr != nil {
				return fmt.Errorf("inspect parent directory for %q: %w", rawPath, lErr)
			}
			if linfo.Mode()&os.ModeSymlink != 0 {
				readTarget, rErr := os.Readlink(cand)
				if rErr != nil {
					return fmt.Errorf("read parent symlink for %q: %w", rawPath, rErr)
				}
				resolved, eErr := filepath.EvalSymlinks(cand)
				if eErr != nil {
					return fmt.Errorf("resolve parent symlink for %q: %w", rawPath, eErr)
				}
				resolved = filepath.Clean(resolved)
				tInfo, sErr := fsident.Stat(resolved)
				if sErr != nil || !tInfo.IsDir() {
					return fmt.Errorf("parent symlink %q does not resolve to a directory", cand)
				}
				if !isLocalWithin(root.CanonDir, resolved) {
					return fmt.Errorf("parent symlink in %q escapes workspace root %q", rawPath, root.RootID)
				}
				parentSymlinks = append(parentSymlinks, ToolParentSymlink{
					LinkPath:       cand,
					ReadlinkTarget: readTarget,
					ResolvedTarget: resolved,
					TargetInfo:     tInfo,
				})
				cur = resolved
				continue
			}
			if !linfo.IsDir() {
				return fmt.Errorf("parent path component %q in %q is not a directory", comp, rawPath)
			}
			parentDirs = append(parentDirs, ToolParentDir{
				DirPath: cand,
				DirInfo: linfo,
			})
			cur = cand
		}
		return nil
	}

	if comps[len(comps)-1] == ".." {
		if err := walkDirComps(comps); err != nil {
			return ToolTargetIntent{}, err
		}
		if cur == root.CanonDir {
			return ToolTargetIntent{
				RawPath:        rawPath,
				AbsPath:        root.RawDir,
				CanonPath:      root.CanonDir,
				Root:           root,
				ParentSymlinks: parentSymlinks,
				ParentDirs:     parentDirs,
				IsRootTarget:   true,
				PreserveLeaf:   preserveLeaf,
			}, nil
		}
		rel, err := filepath.Rel(root.CanonDir, cur)
		if err != nil || !isLocalWithin(root.CanonDir, cur) {
			return ToolTargetIntent{}, fmt.Errorf("target path %q resolves outside workspace root %q", rawPath, root.RootID)
		}
		var leafDirInfo os.FileInfo
		if !parentMissing {
			if st, sErr := fsident.Lstat(cur); sErr == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
				leafDirInfo = st
			}
		}
		return ToolTargetIntent{
			RawPath:        rawPath,
			AbsPath:        filepath.Join(root.RawDir, rel),
			CanonPath:      cur,
			Root:           root,
			ParentSymlinks: parentSymlinks,
			ParentDirs:     parentDirs,
			PreserveLeaf:   preserveLeaf,
			LeafExisted:    !parentMissing,
			LeafIsDir:      !parentMissing,
			LeafDirInfo:    leafDirInfo,
		}, nil
	}

	parentComps := comps[:len(comps)-1]
	leafComp := comps[len(comps)-1]
	if err := walkDirComps(parentComps); err != nil {
		return ToolTargetIntent{}, err
	}

	leafCand := filepath.Join(cur, leafComp)
	canonPath := leafCand
	var (
		leafExisted   bool
		leafIsDir     bool
		leafInfo      os.FileInfo
		leafDirInfo   os.FileInfo
		leafIsSymlink bool
		leafLinkPath  string
		leafReadlink  string
		leafResolved  string
	)
	if !parentMissing {
		linfo, lErr := fsident.Lstat(leafCand)
		if lErr == nil {
			leafExisted = true
			leafInfo = linfo
			if linfo.Mode()&os.ModeSymlink != 0 {
				leafIsSymlink = true
				leafLinkPath = leafCand
				var rErr error
				leafReadlink, rErr = os.Readlink(leafCand)
				if rErr != nil {
					return ToolTargetIntent{}, fmt.Errorf("read symlink %q: %w", rawPath, rErr)
				}
				if !preserveLeaf {
					resolved, eErr := filepath.EvalSymlinks(leafCand)
					if eErr != nil {
						return ToolTargetIntent{}, fmt.Errorf("resolve symlink %q: %w", rawPath, eErr)
					}
					resolved = filepath.Clean(resolved)
					if !isLocalWithin(root.CanonDir, resolved) {
						return ToolTargetIntent{}, fmt.Errorf("file symlink %q points outside workspace root %q", rawPath, root.RootID)
					}
					leafResolved = resolved
					canonPath = resolved
					if tInfo, sErr := os.Stat(resolved); sErr == nil {
						leafIsDir = tInfo.IsDir()
					}
				}
			} else {
				leafIsDir = linfo.IsDir()
				if leafIsDir {
					leafDirInfo = linfo
				}
			}
		} else if !errors.Is(lErr, os.ErrNotExist) {
			return ToolTargetIntent{}, fmt.Errorf("inspect target path %q: %w", rawPath, lErr)
		}
	}

	canonLocalRel, err := filepath.Rel(root.CanonDir, canonPath)
	if err != nil || !isLocalWithin(root.CanonDir, canonPath) {
		return ToolTargetIntent{}, fmt.Errorf("target path %q resolves outside workspace root %q", rawPath, root.RootID)
	}
	absPath := root.RawDir
	if canonLocalRel != "." && canonLocalRel != "" {
		absPath = filepath.Join(root.RawDir, canonLocalRel)
	}
	openDocPath := ""
	var (
		hasOpenDocOrigin bool
		openDocOrigin    engine.DocumentOrigin
	)
	if eng != nil {
		if !containsDotDot(rawPath) {
			if lexAbs, _, rErr := eng.ResolvePath(rawPath); rErr == nil && !isEmptyFSPath(lexAbs) && lexAbs != absPath {
				if lexOrig, ok := eng.DocumentOriginForPath(lexAbs); ok {
					if _, absOpen := eng.DocumentOriginForPath(absPath); !absOpen {
						absPath = lexAbs
						openDocPath = lexAbs
						hasOpenDocOrigin = true
						openDocOrigin = lexOrig
					}
				}
			}
		}
		if openDocPath == "" {
			if orig, ok := eng.DocumentOriginForPath(absPath); ok {
				openDocPath = absPath
				hasOpenDocOrigin = true
				openDocOrigin = orig
			}
		}
	}

	target := ToolTargetIntent{
		RawPath:          rawPath,
		AbsPath:          absPath,
		CanonPath:        canonPath,
		Root:             root,
		ParentSymlinks:   parentSymlinks,
		ParentDirs:       parentDirs,
		PreserveLeaf:     preserveLeaf,
		LeafExisted:      leafExisted,
		LeafIsDir:        leafIsDir,
		LeafInfo:         leafInfo,
		LeafDirInfo:      leafDirInfo,
		LeafIsSymlink:    leafIsSymlink,
		LeafLinkPath:     leafLinkPath,
		LeafReadlink:     leafReadlink,
		LeafResolved:     leafResolved,
		OpenDocPath:      openDocPath,
		HasOpenDocOrigin: hasOpenDocOrigin,
		OpenDocOrigin:    openDocOrigin,
	}

	if eng != nil {
		if preserveLeaf {
			if err := eng.VerifyLeafPathInRootIdentity(rawPath, root); err != nil {
				return ToolTargetIntent{}, err
			}
			if err := eng.VerifyLeafPathInRootIdentity(absPath, root); err != nil {
				return ToolTargetIntent{}, err
			}
		} else {
			if err := eng.VerifyPathInRootIdentity(rawPath, root); err != nil {
				return ToolTargetIntent{}, err
			}
			if err := eng.VerifyPathInRootIdentity(absPath, root); err != nil {
				return ToolTargetIntent{}, err
			}
		}
	}
	return target, nil
}

func resolveTurnGuard(ctx context.Context, req TurnRequest) *TurnGuard {
	if req.guard != nil {
		return req.guard
	}
	return turnGuardFromContext(ctx)
}

func authorizeGuardRootSelector(eng *engine.Engine, guard *TurnGuard, rootSel string, requireWritable bool) (engine.RootIdentity, error) {
	if guard != nil {
		if err := guard.CheckRoute(requireWritable); err != nil {
			if !requireWritable && guard.cancel != nil && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
				guard.cancel()
			}
			return engine.RootIdentity{}, err
		}
	}
	if eng == nil {
		if guard != nil && guard.ScopeBinding().Captured {
			return engine.RootIdentity{}, fmt.Errorf("%w: workspace engine unavailable for captured scope", ErrSessionPolicyDrift)
		}
		return engine.RootIdentity{}, errors.New("workspace engine unavailable")
	}
	if guard != nil && guard.ScopeBinding().Captured {
		sb := guard.ScopeBinding()
		if sb.EngineRef != nil && sb.EngineRef != eng {
			return engine.RootIdentity{}, fmt.Errorf("%w: target engine instance does not match admitted turn engine", ErrSessionPolicyDrift)
		}
		visible := sb.VisibleRoots()
		if len(visible) == 0 {
			return engine.RootIdentity{}, fmt.Errorf("%w: turn has no admitted workspace roots", ErrSessionPolicyDrift)
		}
		var frozen engine.RootIdentity
		if strings.TrimSpace(rootSel) == "" {
			frozen = visible[0]
		} else {
			matched, ok := sb.LookupVisibleRoot(rootSel)
			if !ok {
				return engine.RootIdentity{}, fmt.Errorf("%w: workspace root %q was not visible when this turn was admitted", ErrSessionPolicyDrift, rootSel)
			}
			frozen = matched
		}
		wsRoot, err := eng.ResolveWorkspaceRoot(rootSel)
		if err != nil {
			return engine.RootIdentity{}, fmt.Errorf("%w: workspace root %q unavailable: %v", ErrSessionPolicyDrift, rootSel, err)
		}
		liveID, err := eng.CaptureRootIdentity(wsRoot.Dir)
		if err != nil {
			return engine.RootIdentity{}, fmt.Errorf("%w: capture workspace root %q: %v", ErrSessionPolicyDrift, rootSel, err)
		}
		if !strictSameRootIdentity(frozen, liveID) {
			return engine.RootIdentity{}, fmt.Errorf("%w: workspace root %q identity changed since turn admission", ErrSessionPolicyDrift, rootSel)
		}
		if err := guard.AuthorizeTargetRoot(eng, liveID, requireWritable); err != nil {
			return engine.RootIdentity{}, err
		}
		return liveID, nil
	}
	wsRoot, err := eng.ResolveWorkspaceRoot(rootSel)
	if err != nil {
		return engine.RootIdentity{}, err
	}
	return eng.CaptureRootIdentity(wsRoot.Dir)
}

func authorizeGuardPath(eng *engine.Engine, guard *TurnGuard, rawPath, rootSel string, preserveLeaf, requireWritable bool) (engine.RootIdentity, error) {
	if guard != nil {
		if err := guard.CheckRoute(requireWritable); err != nil {
			if !requireWritable && guard.cancel != nil && (errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, ErrSessionReplaced) || errors.Is(err, ErrManagerClosed)) {
				guard.cancel()
			}
			return engine.RootIdentity{}, err
		}
	}
	if eng == nil {
		if guard != nil && guard.ScopeBinding().Captured && len(guard.VisibleRoots()) == 0 {
			return engine.RootIdentity{}, fmt.Errorf("%w: turn has no admitted workspace roots", ErrSessionPolicyDrift)
		}
		return engine.RootIdentity{}, nil
	}
	if isEmptyFSPath(rawPath) {
		return engine.RootIdentity{}, errors.New("target path is empty")
	}
	if strings.TrimSpace(rootSel) != "" {
		rootID, err := authorizeGuardRootSelector(eng, guard, rootSel, requireWritable)
		if err != nil {
			return engine.RootIdentity{}, err
		}
		if filepath.IsAbs(rawPath) {
			if guard != nil {
				pRoot, err := guard.AuthorizePath(eng, rawPath, preserveLeaf, requireWritable)
				if err != nil {
					return engine.RootIdentity{}, err
				}
				if !strictSameRootIdentity(rootID, pRoot) {
					return engine.RootIdentity{}, fmt.Errorf("%w: target path %q does not belong to root %q", ErrSessionPolicyDrift, rawPath, rootSel)
				}
				return pRoot, nil
			}
			return rootID, nil
		}
		rel := stripLeadingDotSlashRaw(filepath.ToSlash(rawPath))
		if rel == "" || rel == "." {
			return rootID, nil
		}
		if rootID.RootID != "" && strings.HasPrefix(rel, rootID.RootID+"/") {
			candFull := filepath.Join(rootID.RawDir, filepath.FromSlash(rel))
			if _, statErr := os.Lstat(candFull); errors.Is(statErr, os.ErrNotExist) {
				rel = strings.TrimPrefix(rel, rootID.RootID+"/")
			}
		}
		absCand := filepath.Join(rootID.RawDir, filepath.FromSlash(rel))
		if guard != nil {
			pRoot, err := guard.AuthorizePath(eng, absCand, preserveLeaf, requireWritable)
			if err != nil {
				return engine.RootIdentity{}, err
			}
			if !strictSameRootIdentity(rootID, pRoot) {
				return engine.RootIdentity{}, fmt.Errorf("%w: target path %q resolves inside unauthorized workspace root", ErrSessionPolicyDrift, rawPath)
			}
			return pRoot, nil
		}
		return rootID, nil
	}
	if guard != nil {
		return guard.AuthorizePath(eng, rawPath, preserveLeaf, requireWritable)
	}
	return eng.CaptureRootIdentityForPath(rawPath)
}

func authorizeGitStageInputs(eng *engine.Engine, guard *TurnGuard, stageRoot string, stagePaths []string) error {
	if guard == nil {
		return nil
	}
	if err := guard.CheckRoute(true); err != nil {
		return err
	}
	if !guard.ScopeBinding().Captured {
		return nil
	}
	if eng == nil {
		if len(guard.VisibleRoots()) == 0 {
			return fmt.Errorf("%w: turn has no admitted workspace roots", ErrSessionPolicyDrift)
		}
		return nil
	}
	var selectedRoot engine.RootIdentity
	hasSelectedRoot := false
	if stageRoot != "" {
		rID, err := authorizeGuardRootSelector(eng, guard, stageRoot, true)
		if err != nil {
			return err
		}
		selectedRoot = rID
		hasSelectedRoot = true
	}
	for _, p := range stagePaths {
		if p == "." || p == "./" {
			if !hasSelectedRoot {
				if _, err := authorizeGuardRootSelector(eng, guard, "", true); err != nil {
					return err
				}
			}
			continue
		}
		if strings.TrimSpace(p) == "" {
			baseRoot := selectedRoot
			if !hasSelectedRoot {
				var err error
				baseRoot, err = authorizeGuardRootSelector(eng, guard, "", true)
				if err != nil {
					return err
				}
			}
			if _, err := guard.AuthorizePath(eng, filepath.Join(baseRoot.RawDir, p), true, true); err != nil {
				return err
			}
			continue
		}
		if filepath.IsAbs(p) {
			pRoot, err := guard.AuthorizePath(eng, p, true, true)
			if err != nil {
				return err
			}
			if hasSelectedRoot && !strictSameRootIdentity(selectedRoot, pRoot) {
				return fmt.Errorf("%w: git_stage path %q belongs to root %q, outside %q", ErrSessionPolicyDrift, p, pRoot.RootID, stageRoot)
			}
			continue
		}
		if hasSelectedRoot {
			if _, err := authorizeGuardPath(eng, guard, p, stageRoot, true, true); err != nil {
				return err
			}
			continue
		}
		if _, err := guard.AuthorizePath(eng, p, true, true); err != nil {
			return err
		}
	}
	return nil
}

func collectAuthorizedRootView(eng *engine.Engine, guard *TurnGuard) (visible []engine.RootIdentity, validCanon map[string]engine.RootIdentity, unauthCanon []string, err error) {
	if guard == nil || !guard.ScopeBinding().Captured {
		return nil, nil, nil, nil
	}
	if err := guard.CheckRead(); err != nil {
		return nil, nil, nil, err
	}
	sb := guard.ScopeBinding()
	if sb.EngineRef != nil && eng != nil && sb.EngineRef != eng {
		return nil, nil, nil, fmt.Errorf("%w: workspace engine instance changed", ErrSessionPolicyDrift)
	}
	vis := sb.VisibleRoots()
	validCanon = make(map[string]engine.RootIdentity, len(vis))
	for _, r := range vis {
		if eng != nil {
			if vErr := eng.VerifyRootIdentity(r); vErr != nil {
				continue
			}
		}
		visible = append(visible, r)
		if r.CanonDir != "" {
			validCanon[filepath.Clean(r.CanonDir)] = r
		}
	}
	if eng != nil {
		for _, live := range eng.WorkspaceRoots() {
			liveID, cErr := eng.CaptureRootIdentity(live.Dir)
			if cErr != nil {
				if canon := canonicalSchedulePath(live.Dir); canon != "" {
					if _, ok := validCanon[filepath.Clean(canon)]; !ok {
						unauthCanon = append(unauthCanon, filepath.Clean(canon))
					}
				}
				continue
			}
			if _, ok := sb.MatchVisibleTarget(liveID); !ok && liveID.CanonDir != "" {
				unauthCanon = append(unauthCanon, filepath.Clean(liveID.CanonDir))
			}
		}
	}
	return visible, validCanon, unauthCanon, nil
}

func pathOwnedByAuthorizedRoot(eng *engine.Engine, absPath string, validCanon map[string]engine.RootIdentity, unauthCanon []string) bool {
	if isEmptyFSPath(absPath) || len(validCanon) == 0 {
		return false
	}
	cleanAbs := filepath.Clean(absPath)
	canonAbs := canonicalSchedulePath(cleanAbs)
	if canonAbs == "" {
		canonAbs = cleanAbs
	}
	for _, uc := range unauthCanon {
		if isLocalWithin(uc, canonAbs) {
			return false
		}
	}
	if eng != nil {
		owner, _, ok := eng.RootForAbsPath(cleanAbs)
		if !ok {
			return false
		}
		ownerID, err := eng.CaptureRootIdentity(owner.Dir)
		if err != nil {
			return false
		}
		matched, ok := validCanon[filepath.Clean(ownerID.CanonDir)]
		if !ok || !strictSameRootIdentity(matched, ownerID) {
			return false
		}
		return isLocalWithin(matched.CanonDir, canonAbs)
	}
	for canonDir := range validCanon {
		if isLocalWithin(canonDir, canonAbs) {
			return true
		}
	}
	return false
}

func pathInUnauthorizedWorkspaceRoot(eng *engine.Engine, absPath string, validCanon map[string]engine.RootIdentity, unauthCanon []string) bool {
	if isEmptyFSPath(absPath) {
		return false
	}
	cleanAbs := filepath.Clean(absPath)
	canonAbs := canonicalSchedulePath(cleanAbs)
	if canonAbs == "" {
		canonAbs = cleanAbs
	}
	for _, uc := range unauthCanon {
		if isLocalWithin(uc, canonAbs) {
			return true
		}
	}
	if eng != nil {
		if owner, _, ok := eng.RootForAbsPath(cleanAbs); ok {
			ownerID, err := eng.CaptureRootIdentity(owner.Dir)
			if err != nil {
				return true
			}
			matched, ok := validCanon[filepath.Clean(ownerID.CanonDir)]
			if !ok || !strictSameRootIdentity(matched, ownerID) {
				return true
			}
		}
	}
	return false
}

func shouldSkipDirectListDir(rootDir, name string) bool {
	if name == ".git" || name == "node_modules" || name == ".codegraph" || name == ".next" || name == ".venv" || name == "__pycache__" {
		return true
	}
	home, _ := os.UserHomeDir()
	cleanRoot := filepath.Clean(rootDir)
	isBroadRoot := filepath.Dir(cleanRoot) == cleanRoot || (home != "" && cleanRoot == filepath.Clean(home))
	if isBroadRoot {
		switch name {
		case "System", "Volumes", "Library", "Applications", "private", "dev", "proc", "sys", ".Trash", "Pictures", "Movies", "Music":
			return true
		}
	}
	return false
}

func listFilesInAuthorizedRoots(eng *engine.Engine, guard *TurnGuard, pattern, rootSel string) ([]engine.FileEntry, error) {
	visible, validCanon, unauthCanon, err := collectAuthorizedRootView(eng, guard)
	if err != nil {
		return nil, err
	}
	targetRoots := visible
	if strings.TrimSpace(rootSel) != "" {
		selected, err := authorizeGuardRootSelector(eng, guard, rootSel, false)
		if err != nil {
			return nil, err
		}
		targetRoots = []engine.RootIdentity{selected}
	}
	pat := strings.ToLower(strings.TrimSpace(pattern))
	multi := len(visible) > 1
	const maxEntries = 300
	var entries []engine.FileEntry
	for _, r := range targetRoots {
		if len(entries) >= maxEntries {
			break
		}
		rootDir := r.RawDir
		if rootDir == "" {
			rootDir = r.CanonDir
		}
		if err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if len(entries) >= maxEntries {
				return filepath.SkipAll
			}
			name := d.Name()
			if d.IsDir() {
				if path != rootDir {
					if shouldSkipDirectListDir(rootDir, name) {
						return filepath.SkipDir
					}
					if len(unauthCanon) > 0 {
						canonDir := canonicalSchedulePath(path)
						if canonDir == "" {
							canonDir = filepath.Clean(path)
						}
						for _, uc := range unauthCanon {
							if isLocalWithin(uc, canonDir) {
								return filepath.SkipDir
							}
						}
					}
				}
				return nil
			}
			if name == ".DS_Store" {
				return nil
			}
			cleanAbs := filepath.Clean(path)
			if !pathOwnedByAuthorizedRoot(eng, cleanAbs, validCanon, unauthCanon) {
				return nil
			}
			rel, rErr := filepath.Rel(rootDir, path)
			if rErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if multi {
				relSlash = r.RootID + "/" + relSlash
			}
			if pat != "" && !strings.Contains(strings.ToLower(relSlash), pat) {
				return nil
			}
			entries = append(entries, engine.FileEntry{
				RelPath: relSlash,
				AbsPath: cleanAbs,
			})
			return nil
		}); err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelPath < entries[j].RelPath })
	if err := guard.CheckRead(); err != nil {
		return nil, err
	}
	return entries, nil
}

func searchInAuthorizedRoots(ctx context.Context, svc engine.Service, eng *engine.Engine, guard *TurnGuard, searchReq engine.SearchRequest) ([]engine.SearchMatch, error) {
	visible, validCanon, unauthCanon, err := collectAuthorizedRootView(eng, guard)
	if err != nil {
		return nil, err
	}
	targetRoots := visible
	if strings.TrimSpace(searchReq.Root) != "" {
		selected, err := authorizeGuardRootSelector(eng, guard, searchReq.Root, false)
		if err != nil {
			return nil, err
		}
		targetRoots = []engine.RootIdentity{selected}
	}
	maxR := searchReq.MaxResults
	if maxR <= 0 || maxR > 200 {
		maxR = 200
	}
	var out []engine.SearchMatch
	for _, r := range targetRoots {
		if len(out) >= maxR {
			break
		}
		subReq := searchReq
		subReq.Root = r.RawDir
		if subReq.Root == "" {
			subReq.Root = r.CanonDir
		}
		subReq.MaxResults = maxR - len(out)
		hits, sErr := svc.WorkspaceSearch(ctx, subReq)
		if sErr != nil {
			return nil, sErr
		}
		for _, h := range hits {
			if !pathOwnedByAuthorizedRoot(eng, h.AbsPath, validCanon, unauthCanon) {
				continue
			}
			out = append(out, h)
			if len(out) >= maxR {
				break
			}
		}
	}
	if err := guard.CheckRead(); err != nil {
		return nil, err
	}
	return out, nil
}

func sanitizeActiveContextForGuard(eng *engine.Engine, guard *TurnGuard, ac *engine.ActiveContext) *engine.ActiveContext {
	if ac == nil || guard == nil || !guard.ScopeBinding().Captured {
		return ac
	}
	visible, validCanon, unauthCanon, err := collectAuthorizedRootView(eng, guard)
	if err != nil {
		return &engine.ActiveContext{}
	}
	cp := *ac
	visWS := make([]engine.WorkspaceRoot, 0, len(visible))
	for _, r := range visible {
		dir := r.RawDir
		if dir == "" {
			dir = r.CanonDir
		}
		visWS = append(visWS, engine.WorkspaceRoot{Name: r.RootID, Dir: dir})
	}
	cp.Roots = visWS
	cp.MultiRoot = len(visWS) > 1
	if len(visWS) > 0 {
		cp.RootDir = visWS[0].Dir
	} else {
		cp.RootDir = ""
	}
	resolveToAbs := func(p string) string {
		if isEmptyFSPath(p) {
			return ""
		}
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		if eng != nil {
			if abs, _, rErr := eng.ResolvePath(p); rErr == nil {
				return abs
			}
		}
		return p
	}
	fileAllowed := func(p string) bool {
		abs := resolveToAbs(p)
		if !pathOwnedByAuthorizedRoot(eng, abs, validCanon, unauthCanon) {
			return false
		}
		if eng != nil {
			owner, _, ok := eng.RootForAbsPath(abs)
			if !ok {
				return false
			}
			if ownerID, oErr := eng.CaptureRootIdentity(owner.Dir); oErr == nil {
				if matched, mOk := validCanon[filepath.Clean(ownerID.CanonDir)]; mOk {
					if eng.VerifyOpenDocumentRoot(abs, matched) != nil {
						return false
					}
				}
			}
		}
		return true
	}
	if cp.ActiveFile != "" && !fileAllowed(cp.ActiveFile) {
		cp.ActiveFile = ""
		cp.CursorLine = 0
		cp.CursorCol = 0
	}
	if len(ac.OpenFiles) > 0 {
		filtered := make([]string, 0, len(ac.OpenFiles))
		for _, f := range ac.OpenFiles {
			if fileAllowed(f) {
				filtered = append(filtered, f)
			}
		}
		cp.OpenFiles = filtered
	}
	if len(ac.Breakpoints) > 0 {
		filtered := make([]engine.Breakpoint, 0, len(ac.Breakpoints))
		for _, bp := range ac.Breakpoints {
			if pathOwnedByAuthorizedRoot(eng, resolveToAbs(bp.Path), validCanon, unauthCanon) {
				filtered = append(filtered, bp)
			}
		}
		cp.Breakpoints = filtered
	}
	return &cp
}

// makeGuardStageFinalizeCheck returns a strictly non-blocking, in-memory check
// for engine.WithGitStageFinalizeCheck run immediately before cmd.Start(). It
// performs ZERO disk I/O, ZERO subprocesses, and ZERO blocking locks.
func makeGuardStageFinalizeCheck(
	ctx context.Context,
	guard *TurnGuard,
	broker *ApprovalBroker,
	sessionID string,
	snapSessEpoch uint64,
	snapScopeEpoch uint64,
	hasBrokerSnap bool,
	extra func() error,
) func() error {
	return func() error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if extra != nil {
			if err := extra(); err != nil {
				return err
			}
		}
		if hasBrokerSnap && broker != nil && sessionID != "" {
			if broker.SessionEpoch(sessionID) != snapSessEpoch {
				return fmt.Errorf("%w: session approval authority epoch changed before git_stage launch", ErrSessionPolicyDrift)
			}
			if broker.ScopeEpoch(sessionID) != snapScopeEpoch {
				return fmt.Errorf("%w: session scope approval epoch changed before git_stage launch", ErrSessionPolicyDrift)
			}
		}
		if guard != nil && guard.manager != nil {
			guard.manager.mu.RLock()
			err := guard.checkLocalRouteLocked(true)
			guard.manager.mu.RUnlock()
			if err != nil {
				return err
			}
		}
		return nil
	}
}

func captureToolTargetWithSpec(eng *engine.Engine, guard *TurnGuard, spec ToolTargetSpec) (ToolTargetIntent, error) {
	if eng == nil {
		return ToolTargetIntent{}, errors.New("workspace engine unavailable")
	}
	if spec.IsRootDir {
		root, err := authorizeGuardRootSelector(eng, guard, spec.RawPath, true)
		if err != nil {
			return ToolTargetIntent{}, err
		}
		return ToolTargetIntent{
			RawPath:           spec.RawPath,
			AbsPath:           root.RawDir,
			CanonPath:         root.CanonDir,
			Root:              root,
			Role:              spec.Role,
			ExpectedExistence: spec.ExpectedExistence,
			IsRootTarget:      true,
			PreserveLeaf:      spec.PreserveLeaf,
		}, nil
	}
	if isEmptyFSPath(spec.RawPath) {
		return ToolTargetIntent{}, errors.New("target path is empty")
	}
	var (
		root engine.RootIdentity
		err  error
	)
	if guard != nil {
		root, err = guard.AuthorizePath(eng, spec.RawPath, spec.PreserveLeaf, true)
	} else {
		root, err = eng.CaptureRootIdentityForPath(spec.RawPath)
	}
	if err != nil {
		return ToolTargetIntent{}, err
	}
	rawRel, err := resolveRawRelWithinRoot(eng, root, spec.RawPath)
	if err != nil {
		return ToolTargetIntent{}, err
	}
	t, err := walkTargetInRoot(eng, root, spec.RawPath, rawRel, spec.PreserveLeaf)
	if err != nil {
		return ToolTargetIntent{}, err
	}
	t.Role = spec.Role
	t.ExpectedExistence = spec.ExpectedExistence

	// Enforce A3 source/destination preconditions BEFORE approval display so
	// missing delete/rename sources and occupied create/rename destinations
	// fail immediately without showing an approval card.
	switch spec.ExpectedExistence {
	case TargetMustExist:
		srcPre, pErr := eng.CaptureFileSourcePrecondition(t.AbsPath)
		if pErr != nil {
			return ToolTargetIntent{}, pErr
		}
		if !t.Root.SamePhysicalRoot(srcPre.Root) {
			return ToolTargetIntent{}, fmt.Errorf("%w: source root identity mismatch for %q", engine.ErrFilePreconditionFailed, spec.RawPath)
		}
		t.HasSourcePrecond = true
		t.SourcePrecond = srcPre
	case TargetMustNotExist:
		destPre, pErr := eng.CaptureFileDestPrecondition(t.AbsPath)
		if pErr != nil {
			return ToolTargetIntent{}, pErr
		}
		if !t.Root.SamePhysicalRoot(destPre.Root) {
			return ToolTargetIntent{}, fmt.Errorf("%w: destination root identity mismatch for %q", engine.ErrFilePreconditionFailed, spec.RawPath)
		}
		t.HasDestPrecond = true
		t.DestPrecond = destPre
	default:
		if spec.Role == TargetRoleRenameDest {
			t.HasDestPrecond = true
			t.DestPrecond = engine.FileDestPrecondition{
				Root:         t.Root,
				MustNotExist: false,
			}
		}
	}

	// Enforce A2 open document origin verification immediately at capture time
	// so an already-opened clean or dirty document belonging to a replaced
	// physical root at the same path is quarantined and rejected up front.
	if spec.Role == TargetRoleEdit || spec.Role == TargetRoleSave || spec.Role == TargetRoleDefault {
		for _, docPath := range []string{t.AbsPath, t.OpenDocPath} {
			if isEmptyFSPath(docPath) {
				continue
			}
			_, hasOpen := eng.DocumentOriginForPath(docPath)
			if hasOpen || !(t.PreserveLeaf && t.LeafIsSymlink) {
				if vErr := eng.VerifyOpenDocumentRoot(docPath, t.Root); vErr != nil {
					return ToolTargetIntent{}, vErr
				}
			}
		}
	}
	return t, nil
}

func captureToolTargetIntent(eng *engine.Engine, rawPath string, preserveLeaf, isRootDir bool) (ToolTargetIntent, error) {
	return captureToolTargetWithSpec(eng, nil, ToolTargetSpec{
		RawPath:      rawPath,
		PreserveLeaf: preserveLeaf,
		IsRootDir:    isRootDir,
	})
}

func captureToolIntentScope(ctx context.Context, eng *engine.Engine, req TurnRequest) ScopeBinding {
	if guard := resolveTurnGuard(ctx, req); guard != nil {
		return guard.ScopeBinding()
	}
	if eng == nil {
		return ScopeBinding{}
	}
	eff, roots, err := eng.CaptureAllowedRootIdentities(req.ScopeRoot, false, req.ActiveFile)
	if err != nil {
		return ScopeBinding{ScopeRoot: req.ScopeRoot}
	}
	vis, ver, vErr := eng.CaptureWorkspaceRootsSnapshot()
	if vErr != nil {
		vis = roots
		ver = eng.WorkspaceRootsVersion()
	}
	return ScopeBinding{
		ScopeRoot:          req.ScopeRoot,
		EffectiveRoot:      eff,
		AllowedRoots:       roots,
		VisibleAtAdmission: vis,
		RootsVersion:       ver,
		EngineRef:          eng,
		Captured:           true,
	}
}

func dedupeIntentTargetRoots(targets []ToolTargetIntent) []engine.RootIdentity {
	seen := make(map[string]bool, len(targets))
	out := make([]engine.RootIdentity, 0, len(targets))
	for _, t := range targets {
		if !t.Root.Active || isEmptyFSPath(t.Root.CanonDir) {
			continue
		}
		if seen[t.Root.CanonDir] {
			continue
		}
		seen[t.Root.CanonDir] = true
		out = append(out, t.Root)
	}
	return out
}

func captureStagePlanRootIdentities(eng *engine.Engine, plan *engine.GitStagePlan) ([]engine.RootIdentity, error) {
	if eng == nil || plan == nil {
		return nil, nil
	}
	seen := make(map[string]bool)
	var out []engine.RootIdentity
	for _, rp := range plan.Repos() {
		id, err := eng.CaptureRootIdentity(rp.RootDir)
		if err != nil {
			return nil, fmt.Errorf("capture git_stage root identity %q: %w", rp.RootDir, err)
		}
		if !id.Active || isEmptyFSPath(id.CanonDir) {
			return nil, fmt.Errorf("git_stage root identity %q is inactive", rp.RootDir)
		}
		if seen[id.CanonDir] {
			continue
		}
		seen[id.CanonDir] = true
		out = append(out, id)
	}
	return out, nil
}

func splitGoPkgTargetSubdir(pkg string) string {
	trimmed := strings.TrimSpace(pkg)
	if trimmed == "" || trimmed == "." || trimmed == "./..." || trimmed == "..." {
		return ""
	}
	trimmed = strings.TrimSuffix(trimmed, "/...")
	trimmed = strings.TrimSuffix(trimmed, `\...`)
	trimmed = strings.TrimPrefix(filepath.ToSlash(trimmed), "./")
	if trimmed == "" || trimmed == "." {
		return ""
	}
	return filepath.FromSlash(trimmed)
}

func captureGoToolTargetIntent(eng *engine.Engine, guard *TurnGuard, rootSel, pkg string) (ToolTargetIntent, error) {
	wsRoot, localPkg, err := eng.ResolveRootAndPackage(rootSel, pkg)
	if err != nil {
		return ToolTargetIntent{}, err
	}
	if guard != nil {
		rootID, err := eng.CaptureRootIdentity(wsRoot.Dir)
		if err != nil {
			return ToolTargetIntent{}, err
		}
		if err := guard.AuthorizeTargetRoot(eng, rootID, true); err != nil {
			return ToolTargetIntent{}, err
		}
	}
	if sub := splitGoPkgTargetSubdir(localPkg); sub != "" {
		cand := filepath.Join(wsRoot.Dir, sub)
		if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
			if target, tErr := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{
				RawPath: cand,
				Role:    TargetRoleCommand,
			}); tErr == nil {
				return target, nil
			} else if errors.Is(tErr, ErrSessionPolicyDrift) {
				return ToolTargetIntent{}, tErr
			}
		}
	}
	return captureToolTargetWithSpec(eng, guard, ToolTargetSpec{
		RawPath:   wsRoot.Dir,
		Role:      TargetRoleCommand,
		IsRootDir: true,
	})
}

// buildToolWriteIntent constructs an immutable ToolWriteIntent for a direct
// non-Git mutating tool invocation ONCE before beforeToolWrite, approval
// display, category grant lookup, and execution.
func buildToolWriteIntent(
	ctx context.Context,
	eng *engine.Engine,
	req TurnRequest,
	meta ToolMeta,
	raw map[string]any,
) (*ToolWriteIntent, error) {
	if eng == nil || meta.ReadOnly || meta.CanonicalName == "git_stage" {
		return nil, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	guard := resolveTurnGuard(ctx, req)
	str := func(k string) string {
		if raw == nil {
			return ""
		}
		if v, ok := raw[k].(string); ok {
			return v
		}
		return ""
	}

	intent := &ToolWriteIntent{
		Operation: meta.CanonicalName,
		Scope:     captureToolIntentScope(ctx, eng, req),
	}

	addSpec := func(spec ToolTargetSpec) error {
		t, err := captureToolTargetWithSpec(eng, guard, spec)
		if err != nil {
			return err
		}
		intent.Targets = append(intent.Targets, t)
		return nil
	}

	switch meta.CanonicalName {
	case "editor_edit":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if !isEmptyFSPath(p) {
			if err := addSpec(ToolTargetSpec{RawPath: p, Role: TargetRoleEdit}); err != nil {
				return nil, err
			}
		}
		if arr, ok := raw["edits"].([]any); ok {
			for _, elem := range arr {
				if obj, ok := elem.(map[string]any); ok {
					if ep, ok := obj["path"].(string); ok && !isEmptyFSPath(ep) {
						if err := addSpec(ToolTargetSpec{RawPath: ep, Role: TargetRoleEdit}); err != nil {
							return nil, err
						}
					}
				}
			}
		}
		if len(intent.Targets) == 0 {
			return nil, errors.New("editor_edit path is empty")
		}
	case "editor_save":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if err := addSpec(ToolTargetSpec{RawPath: p, Role: TargetRoleSave}); err != nil {
			return nil, err
		}
	case "workspace_create_file":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if err := addSpec(ToolTargetSpec{
			RawPath:           p,
			Role:              TargetRoleCreate,
			ExpectedExistence: TargetMustNotExist,
			PreserveLeaf:      true,
		}); err != nil {
			return nil, err
		}
	case "lsp_format", "lsp_rename":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if err := addSpec(ToolTargetSpec{RawPath: p, Role: TargetRoleEdit}); err != nil {
			return nil, err
		}
	case "debug_toggle_breakpoint":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if err := addSpec(ToolTargetSpec{RawPath: p, Role: TargetRoleDefault}); err != nil {
			return nil, err
		}
	case "workspace_delete_path":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		if err := addSpec(ToolTargetSpec{
			RawPath:           p,
			Role:              TargetRoleDelete,
			ExpectedExistence: TargetMustExist,
			PreserveLeaf:      true,
		}); err != nil {
			return nil, err
		}
	case "workspace_rename_path":
		oldP := str("old_path")
		newP := str("new_path")
		srcTarget, err := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{
			RawPath:           oldP,
			Role:              TargetRoleRenameSource,
			ExpectedExistence: TargetMustExist,
			PreserveLeaf:      true,
		})
		if err != nil {
			return nil, err
		}
		dstTarget, err := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{
			RawPath:           newP,
			Role:              TargetRoleRenameDest,
			ExpectedExistence: TargetMayExist,
			PreserveLeaf:      true,
		})
		if err != nil {
			return nil, err
		}
		samePath := filepath.Clean(srcTarget.AbsPath) == filepath.Clean(dstTarget.AbsPath) &&
			filepath.Clean(srcTarget.CanonPath) == filepath.Clean(dstTarget.CanonPath)
		if !samePath {
			destPre, dErr := eng.CaptureFileDestPrecondition(dstTarget.AbsPath)
			if dErr != nil {
				return nil, dErr
			}
			if !dstTarget.Root.SamePhysicalRoot(destPre.Root) {
				return nil, fmt.Errorf("%w: destination root identity mismatch for %q", engine.ErrFilePreconditionFailed, newP)
			}
			dstTarget.ExpectedExistence = TargetMustNotExist
			dstTarget.HasDestPrecond = true
			dstTarget.DestPrecond = destPre
		}
		intent.Targets = append(intent.Targets, srcTarget, dstTarget)
	case "lsp_apply_code_action":
		if p := str("path"); !isEmptyFSPath(p) {
			if err := addSpec(ToolTargetSpec{RawPath: p, Role: TargetRoleEdit}); err != nil {
				return nil, err
			}
		}
		for _, key := range []string{"paths", "files"} {
			if arr, ok := raw[key].([]any); ok {
				for _, elem := range arr {
					if ep, ok := elem.(string); ok && !isEmptyFSPath(ep) {
						if err := addSpec(ToolTargetSpec{RawPath: ep, Role: TargetRoleEdit}); err != nil {
							return nil, err
						}
					}
				}
			}
		}
		if len(intent.Targets) == 0 {
			if err := addSpec(ToolTargetSpec{RawPath: "", Role: TargetRoleEdit, IsRootDir: true}); err != nil {
				return nil, err
			}
		}
	case "go_test_run", "go_build", "go_vet", "go_profile":
		t, err := captureGoToolTargetIntent(eng, guard, str("root"), str("package"))
		if err != nil {
			return nil, err
		}
		intent.Targets = append(intent.Targets, t)
	case "debug_launch":
		rootSel := str("root")
		prog := str("program")
		if t, err := captureGoToolTargetIntent(eng, guard, rootSel, prog); err == nil {
			intent.Targets = append(intent.Targets, t)
		} else if errors.Is(err, ErrSessionPolicyDrift) {
			return nil, err
		} else if err := addSpec(ToolTargetSpec{RawPath: rootSel, Role: TargetRoleCommand, IsRootDir: true}); err != nil {
			return nil, err
		}
	case "git_commit":
		if err := addSpec(ToolTargetSpec{RawPath: str("root"), Role: TargetRoleCommand, IsRootDir: true}); err != nil {
			return nil, err
		}
	default:
		if isCommandTool(meta.CanonicalName, "") {
			rawBytes, _ := json.Marshal(raw)
			if cmd := req.commandContext(string(rawBytes)); cmd != nil {
				if !isEmptyFSPath(cmd.TargetDir) {
					if t, err := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{RawPath: cmd.TargetDir, Role: TargetRoleCommand}); err == nil {
						intent.Targets = append(intent.Targets, t)
					} else if errors.Is(err, ErrSessionPolicyDrift) {
						return nil, err
					}
				}
				if !isEmptyFSPath(cmd.Directory) && cmd.Directory != cmd.TargetDir {
					if t, err := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{RawPath: cmd.Directory, Role: TargetRoleCommand}); err == nil {
						intent.Targets = append(intent.Targets, t)
					} else if errors.Is(err, ErrSessionPolicyDrift) {
						return nil, err
					}
				}
			}
		} else {
			for _, k := range []string{"path", "old_path", "new_path", "dir"} {
				if v := str(k); !isEmptyFSPath(v) {
					if err := addSpec(ToolTargetSpec{RawPath: v, Role: TargetRoleDefault}); err != nil {
						return nil, err
					}
				}
			}
			if arr, ok := raw["edits"].([]any); ok {
				for _, elem := range arr {
					if obj, ok := elem.(map[string]any); ok {
						if ep, ok := obj["path"].(string); ok && !isEmptyFSPath(ep) {
							if err := addSpec(ToolTargetSpec{RawPath: ep, Role: TargetRoleDefault}); err != nil {
								return nil, err
							}
						}
					}
				}
			}
			if len(intent.Targets) == 0 && !isEmptyFSPath(str("root")) {
				if err := addSpec(ToolTargetSpec{RawPath: str("root"), Role: TargetRoleDefault, IsRootDir: true}); err != nil {
					return nil, err
				}
			}
		}
		if len(intent.Targets) == 0 {
			if err := addSpec(ToolTargetSpec{RawPath: "", Role: TargetRoleDefault, IsRootDir: true}); err != nil {
				return nil, err
			}
		}
	}

	intent.TargetRoots = dedupeIntentTargetRoots(intent.Targets)
	return intent, nil
}

// buildToolWriteIntentForSpecs constructs an immutable ToolWriteIntent from
// ordered per-target role/existence specifications (shared by direct tools and
// scheduledToolService). Only explicit AllowNonWorkspace entries may skip
// workspace resolution; unauthorized roots and real resolution errors fail closed.
func buildToolWriteIntentForSpecs(
	ctx context.Context,
	eng *engine.Engine,
	req TurnRequest,
	operation string,
	requireAllInWorkspace bool,
	specs []ToolTargetSpec,
) (*ToolWriteIntent, error) {
	if eng == nil {
		return nil, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	guard := resolveTurnGuard(ctx, req)
	intent := &ToolWriteIntent{
		Operation: operation,
		Scope:     captureToolIntentScope(ctx, eng, req),
	}
	for _, sp := range specs {
		if isEmptyFSPath(sp.RawPath) && !sp.IsRootDir {
			if requireAllInWorkspace {
				return nil, fmt.Errorf("%s target path is empty", operation)
			}
			continue
		}
		t, err := captureToolTargetWithSpec(eng, guard, sp)
		if err != nil {
			if errors.Is(err, ErrSessionPolicyDrift) || errors.Is(err, engine.ErrFilePreconditionFailed) || errors.Is(err, engine.ErrDocumentOriginDrifted) || errors.Is(err, engine.ErrDocumentDetached) {
				return nil, err
			}
			if requireAllInWorkspace || !sp.AllowNonWorkspace {
				return nil, err
			}
			continue
		}
		intent.Targets = append(intent.Targets, t)
	}
	if len(intent.Targets) == 0 {
		t, err := captureToolTargetWithSpec(eng, guard, ToolTargetSpec{
			RawPath:   "",
			Role:      TargetRoleDefault,
			IsRootDir: true,
		})
		if err != nil {
			return nil, err
		}
		intent.Targets = append(intent.Targets, t)
	}
	intent.TargetRoots = dedupeIntentTargetRoots(intent.Targets)
	return intent, nil
}

// buildToolWriteIntentForPaths constructs an immutable ToolWriteIntent from an
// explicit list of target paths (used by scheduledToolService).
func buildToolWriteIntentForPaths(
	ctx context.Context,
	eng *engine.Engine,
	req TurnRequest,
	operation string,
	preserveLeaf bool,
	requireAllInWorkspace bool,
	paths []string,
) (*ToolWriteIntent, error) {
	specs := make([]ToolTargetSpec, 0, len(paths))
	for _, p := range paths {
		specs = append(specs, ToolTargetSpec{
			RawPath:           p,
			Role:              TargetRoleDefault,
			PreserveLeaf:      preserveLeaf,
			AllowNonWorkspace: !requireAllInWorkspace && filepath.IsAbs(p),
		})
	}
	return buildToolWriteIntentForSpecs(ctx, eng, req, operation, requireAllInWorkspace, specs)
}

// Verify re-proves that EVERY target workspace root (including admission
// visibility membership), parent directory/symlink chain, canonical target
// path, role existence & SameFile source identity (for delete/rename/create),
// leaf kind (allowing legitimate regular-file atomic replacement inside the
// same unchanged root for normal edits), and open editor document origin still
// match the immutable intent captured before approval.
func (intent *ToolWriteIntent) Verify(ctx context.Context, eng *engine.Engine) error {
	if intent == nil {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if intent.Scope.Captured && intent.Scope.EngineRef != nil && eng != nil && intent.Scope.EngineRef != eng {
		return fmt.Errorf("%w: workspace engine instance drifted (%s)", ErrSessionPolicyDrift, intent.Operation)
	}
	for _, r := range intent.TargetRoots {
		if intent.Scope.Captured {
			if err := intent.Scope.AuthorizeVisibleTarget(r); err != nil {
				return fmt.Errorf("write target workspace root unauthorized (%s): %w", intent.Operation, err)
			}
		}
		if err := eng.VerifyRootIdentity(r); err != nil {
			return fmt.Errorf("write target workspace root identity drifted (%s): %w", intent.Operation, err)
		}
	}
	for _, t := range intent.Targets {
		if intent.Scope.Captured {
			if err := intent.Scope.AuthorizeVisibleTarget(t.Root); err != nil {
				return fmt.Errorf("write target workspace root unauthorized (%s %q): %w", intent.Operation, t.RawPath, err)
			}
		}
		if err := eng.VerifyRootIdentity(t.Root); err != nil {
			return fmt.Errorf("write target workspace root identity drifted (%s %q): %w", intent.Operation, t.RawPath, err)
		}

		if t.IsRootTarget {
			if eng != nil && !isEmptyFSPath(t.RawPath) {
				wsRoot, err := eng.ResolveWorkspaceRoot(t.RawPath)
				if err != nil {
					return fmt.Errorf("write target root selector %q no longer resolves (%s): %w", t.RawPath, intent.Operation, err)
				}
				liveRoot, err := eng.CaptureRootIdentity(wsRoot.Dir)
				if err != nil || !strictSameRootIdentity(t.Root, liveRoot) {
					return fmt.Errorf("write target root selector %q physical identity drifted (%s)", t.RawPath, intent.Operation)
				}
			}
			continue
		}

		if eng != nil && !isEmptyFSPath(t.RawPath) {
			liveRoot, err := eng.CaptureRootIdentityForPath(t.RawPath)
			if err != nil || !strictSameRootIdentity(t.Root, liveRoot) {
				return fmt.Errorf("write target %q owning workspace root identity drifted (%s)", t.RawPath, intent.Operation)
			}
		}
		if eng != nil && !isEmptyFSPath(t.AbsPath) {
			if owner, _, ok := eng.RootForAbsPath(t.AbsPath); !ok {
				return fmt.Errorf("write target %q no longer belongs to any registered workspace root (%s)", t.RawPath, intent.Operation)
			} else if ownerID, oErr := eng.CaptureRootIdentity(owner.Dir); oErr != nil || !strictSameRootIdentity(t.Root, ownerID) {
				return fmt.Errorf("write target %q resolved inside unauthorized or drifted root %q (%s)", t.RawPath, owner.Name, intent.Operation)
			}
		}

		// Re-verify parent symlinks along the in-root parent chain.
		for _, ps := range t.ParentSymlinks {
			linfo, err := os.Lstat(ps.LinkPath)
			if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("write target %q parent symlink %q changed or disappeared (%s)", t.RawPath, ps.LinkPath, intent.Operation)
			}
			curRead, err := os.Readlink(ps.LinkPath)
			if err != nil || curRead != ps.ReadlinkTarget {
				return fmt.Errorf("write target %q parent symlink %q was retargeted (%s)", t.RawPath, ps.LinkPath, intent.Operation)
			}
			curResolved, err := filepath.EvalSymlinks(ps.LinkPath)
			if err != nil || filepath.Clean(curResolved) != ps.ResolvedTarget {
				return fmt.Errorf("write target %q parent symlink %q resolved target drifted (%s)", t.RawPath, ps.LinkPath, intent.Operation)
			}
			if !isLocalWithin(t.Root.CanonDir, curResolved) {
				return fmt.Errorf("write target %q parent symlink %q escaped workspace root (%s)", t.RawPath, ps.LinkPath, intent.Operation)
			}
			curInfo, err := os.Stat(curResolved)
			if err != nil || !curInfo.IsDir() || (ps.TargetInfo != nil && !os.SameFile(ps.TargetInfo, curInfo)) {
				return fmt.Errorf("write target %q parent symlink %q target directory was replaced (%s)", t.RawPath, ps.LinkPath, intent.Operation)
			}
		}

		// Re-verify real parent directories (catches dir -> symlink or dir replacement).
		for _, pd := range t.ParentDirs {
			linfo, err := os.Lstat(pd.DirPath)
			if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
				return fmt.Errorf("write target %q parent directory %q changed type or disappeared (%s)", t.RawPath, pd.DirPath, intent.Operation)
			}
			if pd.DirInfo != nil && !os.SameFile(pd.DirInfo, linfo) {
				return fmt.Errorf("write target %q parent directory %q physical identity changed (%s)", t.RawPath, pd.DirPath, intent.Operation)
			}
		}

		// Re-verify canonical path resolution & Engine root containment.
		if eng != nil {
			if t.PreserveLeaf {
				if !isEmptyFSPath(t.RawPath) {
					if err := eng.VerifyLeafPathInRootIdentity(t.RawPath, t.Root); err != nil {
						return fmt.Errorf("write target %q leaf path drifted (%s): %w", t.RawPath, intent.Operation, err)
					}
				}
				if !isEmptyFSPath(t.AbsPath) {
					if err := eng.VerifyLeafPathInRootIdentity(t.AbsPath, t.Root); err != nil {
						return fmt.Errorf("write target %q resolved leaf path drifted (%s): %w", t.RawPath, intent.Operation, err)
					}
				}
			} else {
				if !isEmptyFSPath(t.RawPath) {
					if err := eng.VerifyPathInRootIdentity(t.RawPath, t.Root); err != nil {
						return fmt.Errorf("write target %q path identity drifted (%s): %w", t.RawPath, intent.Operation, err)
					}
				}
				if !isEmptyFSPath(t.AbsPath) {
					if err := eng.VerifyPathInRootIdentity(t.AbsPath, t.Root); err != nil {
						return fmt.Errorf("write target %q resolved path identity drifted (%s): %w", t.RawPath, intent.Operation, err)
					}
				}
			}
		}

		// Re-walk raw path physically to catch any newly created intermediate
		// symlink (e.g. for workspace_create_file under previously missing dirs)
		// or leaf symlink redirection, while allowing regular-file atomic saves.
		if !isEmptyFSPath(t.RawPath) {
			rawRel, err := resolveRawRelWithinRoot(eng, t.Root, t.RawPath)
			if err != nil {
				return fmt.Errorf("write target %q no longer maps inside root (%s): %w", t.RawPath, intent.Operation, err)
			}
			live, err := walkTargetInRoot(eng, t.Root, t.RawPath, rawRel, t.PreserveLeaf)
			if err != nil {
				return fmt.Errorf("write target %q physical path drifted (%s): %w", t.RawPath, intent.Operation, err)
			}
			if live.CanonPath != t.CanonPath {
				return fmt.Errorf("write target %q canonical path drifted (%q -> %q) (%s)", t.RawPath, t.CanonPath, live.CanonPath, intent.Operation)
			}
		}

		// Enforce A3 strict existence & SameFile source identity checks for
		// destructive sources (delete/rename source) and empty destinations
		// (create/rename dest), while preserving regular-file atomic saves for
		// ordinary editor edits.
		switch {
		case t.ExpectedExistence == TargetMustExist || t.HasSourcePrecond:
			curAbsInfo, lErr := os.Lstat(t.AbsPath)
			if lErr != nil {
				return fmt.Errorf("%w: write target %q source unavailable (%s): %w", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation, lErr)
			}
			curCanonInfo, cErr := os.Lstat(t.CanonPath)
			if cErr != nil || !os.SameFile(curAbsInfo, curCanonInfo) {
				return fmt.Errorf("%w: write target %q canonical source identity drifted (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
			}
			curIsLink := curAbsInfo.Mode()&os.ModeSymlink != 0
			curIsDir := !curIsLink && curAbsInfo.IsDir()
			if t.HasSourcePrecond {
				if curIsLink != t.SourcePrecond.ExpectedLink || curIsDir != t.SourcePrecond.ExpectedIsDir {
					return fmt.Errorf("%w: write target %q entry kind changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
				}
				if t.SourcePrecond.ExpectedLink {
					curRead, rErr := os.Readlink(t.AbsPath)
					if rErr != nil || curRead != t.SourcePrecond.ExpectedTarget {
						return fmt.Errorf("%w: write target %q symlink target changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
					}
				}
				if t.SourcePrecond.ExpectedInfo == nil || !os.SameFile(t.SourcePrecond.ExpectedInfo, curAbsInfo) {
					return fmt.Errorf("%w: write target %q physical source identity changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
				}
			} else {
				if !t.LeafExisted || curIsLink != t.LeafIsSymlink || curIsDir != t.LeafIsDir {
					return fmt.Errorf("%w: write target %q source kind changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
				}
				if t.LeafIsSymlink {
					curRead, rErr := os.Readlink(t.AbsPath)
					if rErr != nil || curRead != t.LeafReadlink {
						return fmt.Errorf("%w: write target %q symlink target changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
					}
				}
				if t.LeafInfo != nil && !os.SameFile(t.LeafInfo, curAbsInfo) {
					return fmt.Errorf("%w: write target %q physical source identity changed (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
				}
			}
		case t.ExpectedExistence == TargetMustNotExist || (t.HasDestPrecond && t.DestPrecond.MustNotExist):
			if _, lErr := os.Lstat(t.AbsPath); lErr == nil {
				return fmt.Errorf("%w: write target %q destination already exists (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
			} else if !errors.Is(lErr, os.ErrNotExist) {
				return fmt.Errorf("%w: inspect destination %q (%s): %w", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation, lErr)
			}
			if _, cErr := os.Lstat(t.CanonPath); cErr == nil {
				return fmt.Errorf("%w: write target %q canonical destination already exists (%s)", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation)
			} else if !errors.Is(cErr, os.ErrNotExist) {
				return fmt.Errorf("%w: inspect canonical destination %q (%s): %w", engine.ErrFilePreconditionFailed, t.RawPath, intent.Operation, cErr)
			}
		default:
			// Verify leaf entry kind (reject file <-> dir or symlink substitution,
			// while permitting legitimate regular-file atomic replacement).
			if t.LeafIsSymlink {
				linfo, err := os.Lstat(t.LeafLinkPath)
				if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
					return fmt.Errorf("write target %q leaf symlink changed or disappeared (%s)", t.RawPath, intent.Operation)
				}
				curRead, err := os.Readlink(t.LeafLinkPath)
				if err != nil || curRead != t.LeafReadlink {
					return fmt.Errorf("write target %q leaf symlink was retargeted (%s)", t.RawPath, intent.Operation)
				}
				if !t.PreserveLeaf {
					curResolved, err := filepath.EvalSymlinks(t.LeafLinkPath)
					if err != nil || filepath.Clean(curResolved) != t.LeafResolved || !isLocalWithin(t.Root.CanonDir, curResolved) {
						return fmt.Errorf("write target %q leaf symlink resolved target drifted (%s)", t.RawPath, intent.Operation)
					}
				}
			} else {
				linfo, lErr := os.Lstat(t.CanonPath)
				if lErr == nil {
					if linfo.Mode()&os.ModeSymlink != 0 {
						return fmt.Errorf("write target %q was replaced by a symlink (%s)", t.RawPath, intent.Operation)
					}
					if t.LeafExisted && linfo.IsDir() != t.LeafIsDir {
						return fmt.Errorf("write target %q changed between file and directory (%s)", t.RawPath, intent.Operation)
					}
					if t.LeafDirInfo != nil && (!linfo.IsDir() || !os.SameFile(t.LeafDirInfo, linfo)) {
						return fmt.Errorf("write target %q directory physical identity changed (%s)", t.RawPath, intent.Operation)
					}
				} else if !errors.Is(lErr, os.ErrNotExist) {
					return fmt.Errorf("inspect write target %q (%s): %w", t.RawPath, intent.Operation, lErr)
				}
			}
		}

		// A2: Verify open editor Document origin directly via Engine so an
		// already-opened clean or dirty document from a replaced physical root
		// at the exact same path is immediately quarantined and rejected.
		if eng != nil {
			checkedDocs := make(map[string]bool, 2)
			for _, docPath := range []string{t.AbsPath, t.OpenDocPath} {
				if isEmptyFSPath(docPath) {
					continue
				}
				cleanDoc := filepath.Clean(docPath)
				if checkedDocs[cleanDoc] {
					continue
				}
				checkedDocs[cleanDoc] = true
				curOrig, hasOpen := eng.DocumentOriginForPath(docPath)
				if hasOpen || !(t.PreserveLeaf && t.LeafIsSymlink) {
					if err := eng.VerifyOpenDocumentRoot(docPath, t.Root); err != nil {
						return fmt.Errorf("open editor buffer %q drifted (%s): %w", docPath, intent.Operation, err)
					}
				}
				if t.HasOpenDocOrigin {
					if !hasOpen {
						if t.Role == TargetRoleSave {
							return fmt.Errorf("open editor buffer %q was detached or closed before save (%s): %w", docPath, intent.Operation, engine.ErrDocumentDetached)
						}
					} else if curOrig.OpenGeneration != t.OpenDocOrigin.OpenGeneration {
						return fmt.Errorf("open editor buffer %q generation changed (%d -> %d) (%s): %w", docPath, t.OpenDocOrigin.OpenGeneration, curOrig.OpenGeneration, intent.Operation, engine.ErrDocumentOriginDrifted)
					}
				}
			}
		}
	}
	return nil
}

// parseStrictGitStageArgs strictly validates git_stage arguments BEFORE any
// planning, approval, or Git mutation: paths MUST be a non-empty array whose
// EVERY element is a non-empty string with no NUL bytes (rejecting null,
// numbers, booleans, objects, arrays, and empty strings), and optional root
// MUST be a NUL-free string when present.
func parseStrictGitStageArgs(raw map[string]any) (paths []string, root string, err error) {
	if raw == nil {
		return nil, "", errors.New("git_stage requires a non-empty paths array")
	}
	rawPaths, exists := raw["paths"]
	if !exists || rawPaths == nil {
		return nil, "", errors.New("git_stage paths must be a non-empty array of non-empty strings")
	}
	switch arr := rawPaths.(type) {
	case []any:
		if len(arr) == 0 {
			return nil, "", errors.New("git_stage paths must not be empty")
		}
		paths = make([]string, 0, len(arr))
		for i, item := range arr {
			s, ok := item.(string)
			if !ok {
				return nil, "", fmt.Errorf("git_stage paths[%d] must be a non-empty string (got %T)", i, item)
			}
			if s == "" {
				return nil, "", fmt.Errorf("git_stage paths[%d] must not be empty", i)
			}
			if strings.ContainsRune(s, '\x00') {
				return nil, "", fmt.Errorf("git_stage paths[%d] contains invalid NUL byte", i)
			}
			paths = append(paths, s)
		}
	case []string:
		if err := engine.ValidateGitStagePaths(arr); err != nil {
			return nil, "", err
		}
		paths = slices.Clone(arr)
	default:
		return nil, "", fmt.Errorf("git_stage paths must be an array of strings (got %T)", rawPaths)
	}
	if rv, hasRoot := raw["root"]; hasRoot && rv != nil {
		rs, ok := rv.(string)
		if !ok {
			return nil, "", fmt.Errorf("git_stage root must be a string (got %T)", rv)
		}
		if strings.ContainsRune(rs, '\x00') {
			return nil, "", errors.New("git_stage root contains invalid NUL byte")
		}
		root = rs
	}
	return paths, root, nil
}

type gitStageWriteLeases struct {
	sched           *LiveWriteScheduler
	sessionID       string
	sessionTargetID string
	scopeRoot       string
	primaryRoot     string
	leaseTargetID   string
	leaseRunID      string
	acquired        []string
	reused          []string
}

func (l *gitStageWriteLeases) isOwnedHolder(dir string, holder *LiveWriteEntry) bool {
	if holder == nil {
		return false
	}
	if (l.sessionID != "" && holder.SessionID == l.sessionID) ||
		(l.sessionTargetID != "" && holder.TargetID == l.sessionTargetID) {
		return true
	}
	if holder.SessionID == "" && strings.HasPrefix(holder.TargetID, "plugin-wf-") &&
		l.scopeRoot != "" && sameCanonicalWorkspaceDir(l.scopeRoot, dir) &&
		l.primaryRoot != "" && sameCanonicalWorkspaceDir(l.primaryRoot, dir) {
		return true
	}
	return false
}

// Verify re-checks live write-lease ownership before each repository batch and
// each index.lock retry attempt.
func (l *gitStageWriteLeases) Verify() error {
	if l == nil || l.sched == nil {
		return nil
	}
	for _, slotKey := range l.acquired {
		if !l.sched.IsActiveHolder(slotKey, l.leaseTargetID, l.leaseRunID) {
			return fmt.Errorf("repository %q write lease was lost before staging attempt", slotKey)
		}
	}
	for _, dir := range l.reused {
		if holder := l.sched.HolderEntry(dir); holder != nil && !l.isOwnedHolder(dir, holder) {
			return fmt.Errorf("repository %q write lease is now held by another active task (%s)", dir, holder.TargetID)
		}
	}
	return nil
}

// Release frees every write lease newly acquired for this staging plan in
// reverse canonical order without disturbing any pre-existing caller lease.
func (l *gitStageWriteLeases) Release() {
	if l == nil || l.sched == nil {
		return
	}
	for i := len(l.acquired) - 1; i >= 0; i-- {
		l.sched.CompleteRunAndTakeNext(l.acquired[i], l.leaseTargetID, l.leaseRunID)
	}
	l.acquired = nil
}

// acquireGitStageWriteLeases acquires Hub LiveWriteScheduler leases for every
// target repository in plan in canonical sorted physical-root order AFTER
// approval (never while waiting on user interaction). If the calling session
// or workflow target already holds a repo's non-reentrant lease, ownership is
// verified and reused without re-acquiring or releasing it.
func acquireGitStageWriteLeases(req TurnRequest, plan *engine.GitStagePlan) (*gitStageWriteLeases, error) {
	if plan == nil {
		return nil, nil
	}
	hub := GlobalHub()
	if hub == nil {
		return nil, nil
	}
	sched := hub.Scheduler()
	if sched == nil {
		return nil, nil
	}
	dirs := plan.CanonicalRepoDirs()
	if len(dirs) == 0 {
		return nil, nil
	}
	var sessionTargetID string
	if req.guard != nil {
		sessionTargetID = strings.TrimSpace(req.guard.route.FrozenPolicy.TargetID)
	}
	leases := &gitStageWriteLeases{
		sched:           sched,
		sessionID:       req.SessionID,
		sessionTargetID: sessionTargetID,
		scopeRoot:       req.ScopeRoot,
		primaryRoot:     req.PrimaryRoot,
		leaseTargetID:   "git-stage-" + plan.PlanID(),
		leaseRunID:      plan.PlanID(),
	}

	for _, dir := range dirs {
		if holder := sched.HolderEntry(dir); holder != nil {
			if leases.isOwnedHolder(dir, holder) {
				leases.reused = append(leases.reused, dir)
				continue
			}
			leases.Release()
			return nil, fmt.Errorf("repository %q write lease is held by another active task (%s)", dir, holder.TargetID)
		}
		slotKey, granted, _ := sched.AcquireOrQueueEntryKey(dir, LiveWriteEntry{
			TargetID:  leases.leaseTargetID,
			RunID:     leases.leaseRunID,
			SessionID: req.SessionID,
		})
		if !granted {
			sched.RemoveFromQueue(dir, leases.leaseTargetID)
			leases.Release()
			return nil, fmt.Errorf("repository %q write lease is currently busy", dir)
		}
		if slotKey == "" {
			slotKey = dir
		}
		leases.acquired = append(leases.acquired, slotKey)
	}
	return leases, nil
}

type beforeToolWriteHookKey struct{}
type liveToolPolicyCheckerKey struct{}

// liveToolPolicyCheckFunc validates live local + cross-window execution policy
// and deletion state for sessionID immediately before tool execution and again
// after waiting on approval prompts.
type liveToolPolicyCheckFunc func(sessionID string, requireWritable bool) (SessionPolicyState, error)

// withBeforeToolWriteHook attaches a runtime write-authorization hook onto ctx
// so executeDirectTool (including delegated worker subagents) verifies write
// target ownership both before approval and immediately before mutating files.
func withBeforeToolWriteHook(ctx context.Context, fn func(sessionID, toolName string, resolvedPaths []string) error) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeToolWriteHookKey{}, fn)
}

func beforeToolWriteHookFromContext(ctx context.Context) func(sessionID, toolName string, resolvedPaths []string) error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(beforeToolWriteHookKey{}).(func(sessionID, toolName string, resolvedPaths []string) error)
	return fn
}

func withLiveToolPolicyChecker(ctx context.Context, fn liveToolPolicyCheckFunc) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, liveToolPolicyCheckerKey{}, fn)
}

func liveToolPolicyCheckerFromContext(ctx context.Context) liveToolPolicyCheckFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(liveToolPolicyCheckerKey{}).(liveToolPolicyCheckFunc)
	return fn
}

func resolveDirectToolWritePaths(svc engine.Service, req TurnRequest, meta ToolMeta, raw map[string]any) []string {
	var eng *engine.Engine
	switch typed := svc.(type) {
	case *engine.Engine:
		eng = typed
	case *scheduledToolService:
		eng = typed.Engine
	}

	str := func(k string) string {
		if raw == nil {
			return ""
		}
		if v, ok := raw[k].(string); ok {
			return v
		}
		return ""
	}

	seen := make(map[string]bool)
	var out []string
	addPath := func(p string) {
		if isEmptyFSPath(p) {
			return
		}
		if filepath.IsAbs(p) {
			p = safeCleanFSPath(p)
		}
		key := canonicalSchedulePath(p)
		if key == "" {
			key = p
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}

	resolveRootSelector := func(sel string) string {
		if eng != nil {
			if target, err := eng.ResolveWorkspaceRoot(sel); err == nil && !isEmptyFSPath(target.Dir) {
				return target.Dir
			}
		}
		if isEmptyFSPath(sel) {
			if !isEmptyFSPath(req.PrimaryRoot) {
				return safeCleanFSPath(req.PrimaryRoot)
			}
			return ""
		}
		if filepath.IsAbs(sel) {
			return safeCleanFSPath(sel)
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(sel)), "./"), "/")
		for _, r := range req.WorkspaceRoots {
			if r.Name == trimmed || strings.EqualFold(r.Name, trimmed) {
				return r.Dir
			}
		}
		if !isEmptyFSPath(req.PrimaryRoot) {
			return safeCleanFSPath(filepath.Join(req.PrimaryRoot, filepath.FromSlash(sel)))
		}
		return sel
	}

	resolveOnePath := func(rawPath string) string {
		if isEmptyFSPath(rawPath) {
			return ""
		}
		if filepath.IsAbs(rawPath) {
			return safeCleanFSPath(rawPath)
		}
		if eng != nil {
			if abs, _, err := eng.ResolvePath(rawPath); err == nil && !isEmptyFSPath(abs) {
				return abs
			}
		}
		slash := strings.TrimPrefix(filepath.ToSlash(rawPath), "./")
		head, rest, hasRest := strings.Cut(slash, "/")
		for _, r := range req.WorkspaceRoots {
			if r.Name == head {
				if hasRest && rest != "" {
					return safeCleanFSPath(filepath.Join(r.Dir, filepath.FromSlash(rest)))
				}
				return safeCleanFSPath(r.Dir)
			}
		}
		base := rawFSPath(req.PrimaryRoot)
		if base == "" && eng != nil {
			base = rawFSPath(eng.RootDir())
		}
		if base != "" {
			return safeCleanFSPath(filepath.Join(base, filepath.FromSlash(rawPath)))
		}
		return rawPath
	}

	switch meta.CanonicalName {
	case "editor_edit", "editor_save", "workspace_create_file", "workspace_delete_path", "lsp_format", "lsp_rename", "lsp_apply_code_action", "debug_toggle_breakpoint":
		p := str("path")
		if isEmptyFSPath(p) {
			p = meta.FilePath
		}
		addPath(resolveOnePath(p))
	case "workspace_rename_path":
		addPath(resolveOnePath(str("old_path")))
		addPath(resolveOnePath(str("new_path")))
	case "go_test_run", "go_build", "go_vet", "go_profile":
		rootSel := str("root")
		pkg := str("package")
		if eng != nil {
			if target, _, err := eng.ResolveRootAndPackage(rootSel, pkg); err == nil && !isEmptyFSPath(target.Dir) {
				addPath(target.Dir)
				break
			}
		}
		if !isEmptyFSPath(rootSel) {
			addPath(resolveRootSelector(rootSel))
		}
		if !isEmptyFSPath(pkg) && pkg != "./..." && pkg != "." {
			addPath(resolveOnePath(pkg))
		}
	case "debug_launch":
		rootSel := str("root")
		prog := str("program")
		if eng != nil {
			if target, _, err := eng.ResolveRootAndPackage(rootSel, prog); err == nil && !isEmptyFSPath(target.Dir) {
				addPath(target.Dir)
				break
			}
		}
		if !isEmptyFSPath(rootSel) {
			addPath(resolveRootSelector(rootSel))
		}
		if !isEmptyFSPath(prog) {
			addPath(resolveOnePath(prog))
		}
	case "git_stage":
		paths, rootSel, parseErr := parseStrictGitStageArgs(raw)
		if parseErr != nil {
			if !isEmptyFSPath(str("root")) {
				addPath(resolveRootSelector(str("root")))
			}
			break
		}
		if eng != nil {
			if plan, err := eng.PrepareGitStage(context.Background(), rootSel, paths); err == nil {
				for _, p := range plan.ResolvedWritePaths() {
					addPath(p)
				}
			} else if !isEmptyFSPath(rootSel) {
				addPath(resolveRootSelector(rootSel))
			}
		} else {
			for _, p := range paths {
				addPath(resolveOnePath(p))
			}
		}
		if len(out) == 0 {
			addPath(resolveRootSelector(rootSel))
		}
	case "git_commit":
		addPath(resolveRootSelector(str("root")))
	default:
		for _, k := range []string{"path", "old_path", "new_path", "dir"} {
			if v := str(k); !isEmptyFSPath(v) {
				addPath(resolveOnePath(v))
			}
		}
		if v := str("root"); !isEmptyFSPath(v) {
			addPath(resolveRootSelector(v))
		}
		if v := str("package"); !isEmptyFSPath(v) && v != "./..." && v != "." {
			addPath(resolveOnePath(v))
		}
		if !isEmptyFSPath(meta.FilePath) {
			addPath(resolveOnePath(meta.FilePath))
		}
	}

	if len(out) == 0 {
		if eng != nil && !isEmptyFSPath(eng.RootDir()) {
			addPath(eng.RootDir())
		} else if !isEmptyFSPath(req.PrimaryRoot) {
			addPath(safeCleanFSPath(req.PrimaryRoot))
		}
	}
	return out
}

// openAIToolDef matches the OpenAI Chat Completions `tools` entry schema.
type openAIToolDef struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

type openAIFunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// buildDirectToolDefs returns the OpenAI tool definitions exposed directly over
// Gode's in-process engine.Service (filtered strictly by mode: Plan/Ask only get
// read-only tools; Agent gets the full multi-root IDE toolset).
func buildDirectToolDefs(mode AgentMode) []openAIToolDef {
	return directTurnTools(TurnRequest{Mode: mode})
}

func directTurnTools(req TurnRequest) []openAIToolDef {
	if req.DisableTools {
		return nil
	}
	mode := req.Mode
	def := func(name, desc string, props map[string]any, required []string) openAIToolDef {
		if props == nil {
			props = map[string]any{}
		}
		schema := map[string]any{
			"type":       "object",
			"properties": props,
		}
		if len(required) > 0 {
			schema["required"] = required
		}
		return openAIToolDef{
			Type: "function",
			Function: openAIFunctionDef{
				Name:        name,
				Description: desc,
				Parameters:  schema,
			},
		}
	}
	strProp := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	intProp := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	boolProp := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

	tools := []openAIToolDef{
		def("workspace_roots",
			"List all mounted workspace root directories (primary + attached multi-root folders). In multi-root mode, paths use '<rootName>/<relPath>' or absolute paths.",
			nil, nil),
		def("workspace_files",
			"List workspace files across mounted roots with modified status and LSP diagnostic counts.",
			map[string]any{
				"pattern": strProp("Optional case-insensitive substring filter on relative path"),
				"root":    strProp("Optional workspace root name to filter files to one mounted project"),
			}, nil),
		def("workspace_search",
			"Search text or Go regex across all mounted workspace roots (including live unsaved editor buffers, respecting .gitignore).",
			map[string]any{
				"query":          strProp("Search query or Go regex"),
				"root":           strProp("Optional workspace root name to restrict search"),
				"file_mask":      strProp("Optional file glob mask such as '*.go'"),
				"regex":          boolProp("Interpret query as Go regular expression"),
				"case_sensitive": boolProp("Case-sensitive match"),
				"max_results":    intProp("Max results (default 200)"),
			}, []string{"query"}),
		def("editor_context",
			"Get active IDE state: primary root, mounted multi-root folders, active file, cursor position, open tabs, LSP status, and breakpoints.",
			nil, nil),
		def("editor_read",
			"Read live buffer contents of a file (including unsaved editor edits) with 1-based line numbers.",
			map[string]any{
				"path":       strProp("Workspace-relative path ('<rootName>/<relPath>' in multi-root mode) or absolute path"),
				"start_line": intProp("Optional 1-based start line"),
				"end_line":   intProp("Optional 1-based inclusive end line"),
			}, []string{"path"}),
		def("lsp_diagnostics",
			"Get live compiler errors and warnings from per-root language servers for a file or entire workspace.",
			map[string]any{
				"path": strProp("Optional file path; omit for all workspace diagnostics"),
			}, nil),
		def("lsp_hover",
			"Get type signature and documentation at file:line:col via LSP.",
			map[string]any{
				"path": strProp("File path"),
				"line": intProp("1-based line number"),
				"col":  intProp("1-based column number"),
			}, []string{"path", "line", "col"}),
		def("lsp_definition",
			"Jump to symbol definition at file:line:col via LSP.",
			map[string]any{
				"path": strProp("File path"),
				"line": intProp("1-based line number"),
				"col":  intProp("1-based column number"),
			}, []string{"path", "line", "col"}),
		def("lsp_references",
			"Find all references to symbol at file:line:col via LSP.",
			map[string]any{
				"path":                strProp("File path"),
				"line":                intProp("1-based line number"),
				"col":                 intProp("1-based column number"),
				"include_declaration": boolProp("Include declaration in results"),
			}, []string{"path", "line", "col"}),
		def("lsp_symbols",
			"List functions, methods, structs, interfaces, and fields declared in a file via LSP.",
			map[string]any{"path": strProp("File path")}, []string{"path"}),
		def("lsp_workspace_symbols",
			"Search symbols across all mounted projects via workspace/symbol.",
			map[string]any{"query": strProp("Symbol name substring")}, []string{"query"}),
		def("git_status",
			"Inspect Git repository status. In multi-root workspaces, omit root to inspect all mounted repos or pass root for one repo.",
			map[string]any{"root": strProp("Optional workspace root name")}, nil),
		def("git_diff",
			"Return structured Git diff hunks for a file in any mounted repo.",
			map[string]any{
				"path":   strProp("File path ('<rootName>/<relPath>' or absolute)"),
				"root":   strProp("Optional workspace root name"),
				"staged": boolProp("Inspect staged index diff instead of working tree diff"),
			}, []string{"path"}),
		def("git_log",
			"Return recent Git commits for the primary or selected mounted repository.",
			map[string]any{
				"root":  strProp("Optional workspace root name"),
				"limit": intProp("Maximum commits (default 20)"),
				"query": strProp("Optional commit filter"),
			}, nil),
		def("git_blame",
			"Return line-by-line Git blame for a file.",
			map[string]any{
				"path": strProp("File path"),
				"root": strProp("Optional workspace root name"),
			}, []string{"path"}),
		def("debug_state",
			"Inspect current Delve debug session state: paused file:line, goroutines, call stack, and local variables.",
			nil, nil),
		def("debug_list_breakpoints",
			"List all active user and AI breakpoints across the workspace.",
			nil, nil),
	}

	if len(req.localSkills) > 0 {
		tools = append(tools, def("load_skill", "Read the instructions of a matching skill from available_skills.", map[string]any{
			"name":      strProp("Exact skill name, never a path"),
			"arguments": strProp("Optional user arguments for this skill"),
		}, []string{"name"}))
	}

	if mode != ModeAsk {
		tools = append(tools,
			def("update_plan",
				"Create or update the turn's lightweight task checklist card. Call once before multi-step work with a concise 1-sentence intro (in the user's language) and concrete items (first active item in_progress), advance with {\"advance\": true} or {\"done\": [...], \"start\": N}, and BEFORE writing your final response mark every completed item done so finished steps never remain incomplete.",
				map[string]any{
					"intro": strProp("Short 1-sentence overview in the user's language shown at the top of the checklist card"),
					"items": map[string]any{
						"type":        "array",
						"description": "Ordered checklist items with status (pending, in_progress, done, failed)",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"content": strProp("Short imperative step title"),
								"status":  strProp("One of: pending, in_progress, done, failed"),
							},
							"required": []string{"content"},
						},
					},
					"steps": map[string]any{
						"type":        "array",
						"description": "Alias for items",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"title":  strProp("Short imperative step title"),
								"status": strProp("One of: pending, in_progress, done, failed"),
							},
							"required": []string{"title", "status"},
						},
					},
					"advance": boolProp("Mark the current in_progress item done and start the next pending item"),
					"done": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer"},
						"description": "1-based item numbers to mark done",
					},
					"start": intProp("1-based item number to mark in_progress"),
					"fail":  intProp("1-based item number to mark failed"),
				}, nil),
			def("ask_user_question",
				"Ask the user a structured clarifying question with selectable options and wait for their reply before proceeding.",
				map[string]any{
					"header":   strProp("Short title for the question card"),
					"question": strProp("Clear question to ask the user"),
					"options": map[string]any{
						"type":        "array",
						"description": "Optional clickable choices for the user",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"label":       strProp("Concise option label"),
								"description": strProp("Optional brief detail"),
							},
							"required": []string{"label"},
						},
					},
				}, []string{"question"}),
		)
	}

	if mode == ModePlan || mode == ModeAsk {
		return tools
	}

	if req.canDelegate() {
		roles := []string{"explorer"}
		if req.Approval != ApprovalReadOnly {
			roles = append(roles, "worker")
		}
		tools = append(tools, def("delegate_task",
			"Delegate a self-contained task using the current model. The agent has workspace tools but no conversation history. Independent explorers run in parallel. Workers run serially with your session permissions.",
			map[string]any{
				"role":        map[string]any{"type": "string", "enum": roles, "description": "Default explorer for read-only investigation. Choose worker only for an authorized implementation task."},
				"description": strProp("Short task title for the user's progress view"),
				"prompt":      strProp("Specific task, scope and evidence to return"),
			}, []string{"description", "prompt"}))
	}

	// Mutating / execution tools — only exposed in Agent mode.
	mutating := []openAIToolDef{
		def("editor_edit",
			"Edit a file's live editor buffer (immediately visible in editor with Pre-Turn Checkpoint & Hunk review) and sync to LSP. Leave save=false so user can review hunks before saving.",
			map[string]any{
				"path":      strProp("File path ('<rootName>/<relPath>' in multi-root mode)"),
				"old_text":  strProp("Exact substring to replace (required unless full_file=true)"),
				"new_text":  strProp("Replacement text"),
				"full_file": boolProp("Replace entire buffer with new_text"),
				"save":      boolProp("Write to disk immediately (default false for buffer review)"),
			}, []string{"path", "new_text"}),
		def("workspace_create_file",
			"Create a new file safely inside any mounted workspace root.",
			map[string]any{
				"path":    strProp("New file path ('<rootName>/<relPath>' in multi-root mode)"),
				"content": strProp("Initial UTF-8 file contents"),
			}, []string{"path"}),
		def("workspace_rename_path",
			"Rename or move a file/directory safely inside mounted roots.",
			map[string]any{
				"old_path": strProp("Existing path"),
				"new_path": strProp("Target path"),
			}, []string{"old_path", "new_path"}),
		def("workspace_delete_path",
			"Delete a file or directory safely inside mounted roots (workspace root dirs are protected).",
			map[string]any{"path": strProp("Path to delete")}, []string{"path"}),
		def("lsp_format",
			"Format a buffer via its project's language server or configured formatter.",
			map[string]any{"path": strProp("File path")}, []string{"path"}),
		def("lsp_rename",
			"Perform compiler-safe symbol rename via LSP across files.",
			map[string]any{
				"path":     strProp("File path"),
				"line":     intProp("1-based line"),
				"col":      intProp("1-based col"),
				"new_name": strProp("New identifier name"),
			}, []string{"path", "line", "col", "new_name"}),
		def("go_test_run",
			"Run `go test -json` in the primary or selected multi-root Go module and return structured pass/fail results (also updates GUI Tests panel).",
			map[string]any{
				"root":     strProp("Optional workspace root name (or prefix package with './<rootName>/...')"),
				"package":  strProp("Go package pattern (default './...')"),
				"run":      strProp("Optional -run test name regex"),
				"race":     boolProp("Enable -race detector"),
				"coverage": boolProp("Enable coverage summary"),
			}, nil),
		def("go_build",
			"Run `go build` in the primary or selected multi-root Go module.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"package": strProp("Go package pattern (default './...')"),
			}, nil),
		def("go_vet",
			"Run `go vet` static analysis in the primary or selected multi-root Go module.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"package": strProp("Go package pattern (default './...')"),
			}, nil),
		def("debug_toggle_breakpoint",
			"Toggle an AI-tagged breakpoint at file:line (shown immediately in editor gutter).",
			map[string]any{
				"path":      strProp("File path"),
				"line":      intProp("1-based line number"),
				"condition": strProp("Optional condition expression"),
			}, []string{"path", "line"}),
		def("debug_launch",
			"Launch a Go program or test under Delve DAP using shared breakpoints.",
			map[string]any{
				"root":    strProp("Optional workspace root name"),
				"mode":    strProp("'debug' (default) or 'test'"),
				"program": strProp("Package path, e.g. '.' or './cmd/app'"),
				"args": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional program or test arguments",
				},
			}, nil),
		def("git_stage",
			"Stage files into their owning Git repository index.",
			map[string]any{
				"paths": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "File paths to stage",
				},
				"root": strProp("Optional workspace root name"),
			}, []string{"paths"}),
		def("git_commit",
			"Commit staged changes in the primary or selected mounted repository.",
			map[string]any{
				"message": strProp("Commit message"),
				"root":    strProp("Optional workspace root name"),
			}, []string{"message"}),
	}
	return append(tools, mutating...)
}

// executeDirectTool invokes Gode's in-process engine.Service directly for a
// native LLM function call, enforcing mode & built-in ApprovalBroker rules.
func executeDirectTool(
	ctx context.Context,
	svc engine.Service,
	broker *ApprovalBroker,
	req TurnRequest,
	name string,
	argsJSON string,
) (output string, isErr bool, added, deleted int) {
	meta := ClassifyTool(name, argsJSON)

	// Handle UI-coordinated meta tools that do not depend on engine.Service.
	switch meta.CanonicalName {
	case "load_skill":
		body, failed := req.loadSkill(argsJSON)
		return body, failed, 0, 0
	case "update_plan", "TodoWrite", "update_steps":
		if steps, ok := ParsePlanStepsFromJSON([]byte(argsJSON)); ok {
			return fmt.Sprintf("Plan updated (%d steps).", len(steps)), false, 0, 0
		}
		var delta struct {
			Intro       string      `json:"intro"`
			Explanation string      `json:"explanation"`
			Advance     bool        `json:"advance"`
			Done        flexIntList `json:"done"`
			Start       flexIntList `json:"start"`
			Fail        flexIntList `json:"fail"`
		}
		if json.Unmarshal([]byte(argsJSON), &delta) == nil &&
			(delta.Advance || len(delta.Done) > 0 || len(delta.Start) > 0 || len(delta.Fail) > 0 ||
				strings.TrimSpace(delta.Intro) != "" || strings.TrimSpace(delta.Explanation) != "") {
			return "Plan updated.", false, 0, 0
		}
		return "invalid plan steps payload", true, 0, 0
	case "ask_user_question", "AskUserQuestion":
		if broker == nil {
			return "interactive question broker is not available", true, 0, 0
		}
		var qPayload struct {
			Header   string           `json:"header"`
			Question string           `json:"question"`
			Options  []QuestionOption `json:"options"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &qPayload); err != nil {
			return fmt.Sprintf("invalid ask_user_question JSON: %v", err), true, 0, 0
		}
		qText := strings.TrimSpace(qPayload.Question)
		if qText == "" {
			return "question cannot be empty", true, 0, 0
		}
		ans, err := broker.RequestQuestion(ctx, PendingQuestion{
			SessionID: req.SessionID,
			Header:    strings.TrimSpace(qPayload.Header),
			Question:  qText,
			Options:   qPayload.Options,
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		return "User answered: " + ans, false, 0, 0
	}

	if svc == nil {
		return "workspace engine is not available", true, 0, 0
	}
	start := time.Now()
	defer func() {
		status := "ok"
		errMsg := ""
		if isErr {
			status = "error"
			lower := strings.ToLower(output)
			if strings.Contains(output, "拒绝") || strings.Contains(output, "拦截") || strings.Contains(lower, "denied") || strings.Contains(lower, "disabled") {
				status = "denied"
			}
			errMsg = output
		}
		_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
			Tool:       meta.CanonicalName,
			Args:       argsJSON,
			DurationMs: time.Since(start).Milliseconds(),
			Status:     status,
			Source:     "builtin-direct",
			Error:      errMsg,
		})
	}()
	if (req.Mode == ModePlan || req.Mode == ModeAsk) && !meta.ReadOnly {
		return fmt.Sprintf("tool %q is disabled in %s mode (read-only)", meta.CanonicalName, req.Mode), true, 0, 0
	}
	var raw map[string]any
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
			return fmt.Sprintf("invalid tool arguments JSON: %v", err), true, 0, 0
		}
	}
	str := func(k string) string {
		if v, ok := raw[k].(string); ok {
			return v
		}
		return ""
	}
	num := func(k string) int {
		if v, ok := raw[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	flag := func(k string) bool {
		if v, ok := raw[k].(bool); ok {
			return v
		}
		return false
	}

	// Strict early argument decoding for git_stage (rejecting null, non-string,
	// empty, or NUL-containing items BEFORE planning, approval, or mutation).
	var (
		stagePaths       []string
		stageRoot        string
		stagePlan        *engine.GitStagePlan
		stageHandle      *engine.GitStagePlanHandle
		stageTargetRoots []engine.RootIdentity
		writeIntent      *ToolWriteIntent
	)
	var eng *engine.Engine
	switch typed := svc.(type) {
	case *engine.Engine:
		eng = typed
	case *scheduledToolService:
		eng = typed.Engine
	}
	if meta.CanonicalName == "git_stage" {
		var parseErr error
		stagePaths, stageRoot, parseErr = parseStrictGitStageArgs(raw)
		if parseErr != nil {
			return parseErr.Error(), true, 0, 0
		}
	}

	// Collect all target paths affected by this tool (e.g. both old_path and new_path for rename,
	// plus any batch edit entries) so ScopeRoot confinement cannot be bypassed.
	checkPaths := []string{meta.FilePath}
	if meta.CanonicalName == "workspace_rename_path" {
		if oldP := rawFSPath(str("old_path")); oldP != "" {
			checkPaths = append(checkPaths, oldP)
		}
	}
	if arr, ok := raw["edits"].([]any); ok {
		for _, elem := range arr {
			if obj, ok := elem.(map[string]any); ok {
				if ep, ok := obj["path"].(string); ok && !isEmptyFSPath(ep) {
					checkPaths = append(checkPaths, ep)
				}
			}
		}
	}

	checkLiveToolPolicy := func() (TurnRequest, string, bool) {
		effReq := req
		if liveChecker := liveToolPolicyCheckerFromContext(ctx); liveChecker != nil {
			liveState, err := liveChecker(req.SessionID, !meta.ReadOnly)
			if err != nil {
				return effReq, err.Error(), true
			}
			if liveState.Initialized {
				if liveState.Deleted {
					return effReq, ErrSessionReplaced.Error(), true
				}
				if !meta.ReadOnly && (liveState.ForceReadOnly || liveState.Mode == ModeAsk || liveState.Mode == ModePlan) {
					return effReq, fmt.Sprintf("tool %q is disabled: session became read-only (%s)", meta.CanonicalName, liveState.Mode), true
				}
				effReq.Approval = StricterApprovalPolicy(req.Approval, liveState.Approval)
				if liveState.Mode == ModeAsk || liveState.Mode == ModePlan {
					effReq.Mode = liveState.Mode
				}
			}
		}
		if (effReq.Mode == ModePlan || effReq.Mode == ModeAsk) && !meta.ReadOnly {
			return effReq, fmt.Sprintf("tool %q is disabled in %s mode (read-only)", meta.CanonicalName, effReq.Mode), true
		}
		for _, tp := range checkPaths {
			if denied, reason := isDeniedByDontAsk(effReq, meta, tp); denied {
				return effReq, reason, true
			}
		}
		// Under dontAsk (ApprovalReadOnly), disallow editor_edit with save=true (direct disk write).
		if effReq.Approval == ApprovalReadOnly && meta.CanonicalName == "editor_edit" && flag("save") {
			return effReq, "当前权限为「不询问 (dontAsk)」，已自动拦截直接落盘保存 (save=true)", true
		}
		return effReq, "", false
	}

	mergeStricterTurnRequest := func(prev, next TurnRequest) TurnRequest {
		out := prev
		out.Approval = StricterApprovalPolicy(prev.Approval, next.Approval)
		if next.Mode == ModeAsk || next.Mode == ModePlan {
			out.Mode = next.Mode
		}
		return out
	}

	effReq, denyMsg, denied := checkLiveToolPolicy()
	if denied {
		return denyMsg, true, 0, 0
	}

	guard := resolveTurnGuard(ctx, req)
	if meta.ReadOnly && guard != nil {
		if err := guard.CheckRead(); err != nil {
			return err.Error(), true, 0, 0
		}
	}

	// Prepare the immutable GitStagePlan (for git_stage) OR immutable
	// ToolWriteIntent (for all non-Git mutating tools) ONCE before
	// beforeToolWrite, scope checks, approval display, and execution so every
	// stage consumes the exact same verified physical target set.
	if meta.CanonicalName == "git_stage" {
		if err := authorizeGitStageInputs(eng, guard, stageRoot, stagePaths); err != nil {
			return err.Error(), true, 0, 0
		}
		planCtx := ctx
		if req.SessionID != "" {
			planCtx = engine.WithGitStageCallerKey(planCtx, "direct:"+req.SessionID)
		}
		var planErr error
		switch typed := svc.(type) {
		case *engine.Engine:
			stagePlan, planErr = typed.PrepareGitStage(planCtx, stageRoot, stagePaths)
		case *scheduledToolService:
			stagePlan, planErr = typed.PrepareGitStage(planCtx, stageRoot, stagePaths)
		default:
			if planner, ok := svc.(engine.GitStagePlanService); ok {
				stageHandle, planErr = planner.PrepareGitStageHandle(planCtx, stagePaths, stageRoot)
			}
		}
		if planErr != nil {
			return planErr.Error(), true, 0, 0
		}
		if stagePlan != nil && eng != nil {
			var capErr error
			stageTargetRoots, capErr = captureStagePlanRootIdentities(eng, stagePlan)
			if capErr != nil {
				return capErr.Error(), true, 0, 0
			}
			if guard != nil {
				for _, r := range stageTargetRoots {
					if err := guard.AuthorizeTargetRoot(eng, r, true); err != nil {
						return err.Error(), true, 0, 0
					}
				}
				for _, wp := range stagePlan.ResolvedWritePaths() {
					if _, err := guard.AuthorizePath(eng, wp, true, true); err != nil {
						return err.Error(), true, 0, 0
					}
				}
			}
		} else if stageHandle != nil && guard != nil && eng != nil {
			for _, rp := range stageHandle.Repos {
				if _, err := authorizeGuardRootSelector(eng, guard, rp.RootDir, true); err != nil {
					return err.Error(), true, 0, 0
				}
			}
			for _, wp := range stageHandle.WritePaths {
				if _, err := guard.AuthorizePath(eng, wp, true, true); err != nil {
					return err.Error(), true, 0, 0
				}
			}
		}
		var planCheckPaths []string
		if stagePlan != nil {
			for _, rp := range stagePlan.Repos() {
				for _, t := range rp.Targets {
					if t.WholeRepo || t.LocalRel == "" || t.LocalRel == "." {
						planCheckPaths = append(planCheckPaths, rp.RootName)
					} else {
						planCheckPaths = append(planCheckPaths, rp.RootName+"/"+t.LocalRel)
					}
				}
			}
		} else if stageHandle != nil {
			for _, rp := range stageHandle.Repos {
				for _, t := range rp.Targets {
					if t.WholeRepo || t.LocalRel == "" || t.LocalRel == "." {
						planCheckPaths = append(planCheckPaths, rp.RootName)
					} else {
						planCheckPaths = append(planCheckPaths, rp.RootName+"/"+t.LocalRel)
					}
				}
			}
		}
		if len(planCheckPaths) > 0 {
			checkPaths = planCheckPaths
			effScoped, scopeDenyMsg, scopeDenied := checkLiveToolPolicy()
			if scopeDenied {
				return scopeDenyMsg, true, 0, 0
			}
			effReq = mergeStricterTurnRequest(effReq, effScoped)
		}
	} else if !meta.ReadOnly && eng != nil {
		var intentErr error
		writeIntent, intentErr = buildToolWriteIntent(ctx, eng, effReq, meta, raw)
		if intentErr != nil {
			return intentErr.Error(), true, 0, 0
		}
		if writeIntent != nil && len(writeIntent.Targets) > 0 {
			var intentCheckPaths []string
			for _, t := range writeIntent.Targets {
				if t.IsRootTarget && t.Root.RootID != "" {
					intentCheckPaths = append(intentCheckPaths, t.Root.RootID)
				} else if !isEmptyFSPath(t.AbsPath) {
					intentCheckPaths = append(intentCheckPaths, eng.VirtualRelPath(t.AbsPath))
				}
			}
			if len(intentCheckPaths) > 0 {
				checkPaths = intentCheckPaths
				effScoped, scopeDenyMsg, scopeDenied := checkLiveToolPolicy()
				if scopeDenied {
					return scopeDenyMsg, true, 0, 0
				}
				effReq = mergeStricterTurnRequest(effReq, effScoped)
			}
		}
	}

	checkBeforeToolWrite := func() (string, bool) {
		if meta.ReadOnly {
			return "", false
		}
		var resolvedPaths []string
		if stagePlan != nil {
			resolvedPaths = stagePlan.ResolvedWritePaths()
		} else if stageHandle != nil {
			resolvedPaths = slices.Clone(stageHandle.WritePaths)
		} else if writeIntent != nil && len(writeIntent.ResolvedWritePaths()) > 0 {
			resolvedPaths = writeIntent.ResolvedWritePaths()
		} else {
			resolvedPaths = resolveDirectToolWritePaths(svc, req, meta, raw)
		}
		if writeHook := beforeToolWriteHookFromContext(ctx); writeHook != nil {
			if err := writeHook(req.SessionID, meta.CanonicalName, resolvedPaths); err != nil {
				return err.Error(), true
			}
			if guard != nil && liveToolPolicyCheckerFromContext(ctx) == nil {
				if err := guard.CheckRoute(true); err != nil {
					return err.Error(), true
				}
			}
			return "", false
		}
		if guard != nil {
			if err := guard.CheckWrite(meta.CanonicalName, resolvedPaths); err != nil {
				return err.Error(), true
			}
		}
		return "", false
	}
	if denyMsg, denied := checkBeforeToolWrite(); denied {
		return denyMsg, true, 0, 0
	}
	// Re-check live policy AFTER beforeToolWrite so any policy tightening that
	// occurred during beforeToolWrite (e.g. Auto -> Review) updates effReq and
	// recomputes approval requirements before execution.
	if !meta.ReadOnly {
		effAfterWriteCheck, denyMsg, denied := checkLiveToolPolicy()
		if denied {
			return denyMsg, true, 0, 0
		}
		effReq = mergeStricterTurnRequest(effReq, effAfterWriteCheck)
	}

	computeNeedAppr := func(r TurnRequest) (bool, string) {
		for _, tp := range checkPaths {
			if n, reason := needsBuiltInApproval(r, meta, tp); n {
				return true, reason
			}
		}
		return false, ""
	}
	_, taskServiceGuardsOperations := svc.(*scheduledToolService)
	requestApproval := func(reason string) (string, bool) {
		if broker == nil {
			return fmt.Sprintf("tool %q requires approval (%s) but approval broker is unavailable", meta.CanonicalName, reason), true
		}
		if meta.CanonicalName == "git_stage" && stagePlan == nil && stageHandle == nil {
			return "git_stage requires immutable plan service for approval-bound execution", true
		}
		pending := PendingApproval{
			SessionID: req.SessionID,
			ToolName:  meta.CanonicalName,
			Category:  meta.Category,
			Verb:      meta.Verb,
			Target:    meta.Target,
			Reason:    reason,
			InputJSON: argsJSON,
			Preview:   formatApprovalPreview(meta, argsJSON),
		}
		if meta.CanonicalName == "git_stage" && stagePlan != nil {
			if summary := stagePlan.ApprovalSummary(); summary != "" {
				pending.Target = summary
			}
			if preview := stagePlan.ApprovalPreview(); preview != "" {
				pending.Preview = preview
			}
			pending.PlanID = stagePlan.PlanID()
			pending.PlanFingerprint = stagePlan.Fingerprint()
			pending.TargetRoots = slices.Clone(stageTargetRoots)
			pending.ValidatePlan = func(vctx context.Context) bool {
				if guard != nil {
					if err := guard.CheckRoute(true); err != nil {
						return false
					}
					for _, r := range stageTargetRoots {
						if err := guard.AuthorizeTargetRoot(eng, r, true); err != nil {
							return false
						}
					}
				}
				return stagePlan.Verify(vctx) == nil
			}
			if directEng, ok := svc.(*engine.Engine); ok {
				req.scopeDirectGitStagePlan(directEng, &pending, stagePlan)
			}
		} else if meta.CanonicalName == "git_stage" && stageHandle != nil {
			if stageHandle.Summary != "" {
				pending.Target = stageHandle.Summary
			}
			pending.PlanID = stageHandle.PlanID
			pending.PlanFingerprint = stageHandle.Fingerprint
			if planner, ok := svc.(engine.GitStagePlanService); ok {
				hID := stageHandle.HandleID
				pending.ValidatePlan = func(vctx context.Context) bool {
					if guard != nil {
						if err := guard.CheckRoute(true); err != nil {
							return false
						}
					}
					if req.SessionID != "" {
						vctx = engine.WithGitStageCallerKey(vctx, "direct:"+req.SessionID)
					}
					return planner.VerifyGitStageHandle(vctx, hID) == nil
				}
			}
		} else {
			if writeIntent != nil {
				pending.TargetRoots = slices.Clone(writeIntent.TargetRoots)
				pending.VerifyTargets = func(vctx context.Context) bool {
					if guard != nil {
						if err := guard.CheckRoute(true); err != nil {
							return false
						}
					}
					return writeIntent.Verify(vctx, eng) == nil
				}
			}
			if directEng, ok := svc.(*engine.Engine); ok {
				req.scopeDirectCommand(directEng, &pending, raw)
			}
		}
		if _, err := broker.RequestDecision(ctx, pending); err != nil {
			return err.Error(), true
		}
		return "", false
	}

	needAppr, reason := computeNeedAppr(effReq)
	waitedForApproval := false
	if needAppr && !taskServiceGuardsOperations {
		if denyMsg, denied := requestApproval(reason); denied {
			return denyMsg, true, 0, 0
		}
		waitedForApproval = true
	}
	strSlice := func(k string) []string {
		arr, ok := raw[k].([]any)
		if !ok {
			return nil
		}
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}

	marshalCap := func(v any) (string, bool) {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err.Error(), true
		}
		s := string(b)
		if len(s) > 24_000 {
			s = s[:24_000] + "\n... [truncated]"
		}
		return s, false
	}

	// A stop can arrive after the tool-start event or while the approval
	// card is visible. Some buffer operations don't inspect the context.
	if err := ctx.Err(); err != nil {
		return err.Error(), true, 0, 0
	}
	// Re-verify live policy (including Review tightening, dontAsk, cross-window
	// delete, or mode tightening) and write ownership immediately before mutating.
	if waitedForApproval || !meta.ReadOnly {
		effPost, denyMsg, denied := checkLiveToolPolicy()
		if denied {
			return denyMsg, true, 0, 0
		}
		effReq = mergeStricterTurnRequest(effReq, effPost)
		if !waitedForApproval && !meta.ReadOnly && !taskServiceGuardsOperations {
			if needAfter, reasonAfter := computeNeedAppr(effReq); needAfter {
				if denyMsg, denied := requestApproval(reasonAfter); denied {
					return denyMsg, true, 0, 0
				}
				waitedForApproval = true
				if err := ctx.Err(); err != nil {
					return err.Error(), true, 0, 0
				}
				if _, denyMsg, denied := checkLiveToolPolicy(); denied {
					return denyMsg, true, 0, 0
				}
			}
		}
	}
	if waitedForApproval {
		if denyMsg, denied := checkBeforeToolWrite(); denied {
			return denyMsg, true, 0, 0
		}
		if _, denyMsg, denied := checkLiveToolPolicy(); denied {
			return denyMsg, true, 0, 0
		}
	}
	// Re-verify the immutable ToolWriteIntent (physical workspace RootIdentity,
	// parent symlink/directory chain, canonical path, role/existence/SameFile
	// preconditions, and open buffer origin) AND frozen TurnGuard write route
	// IMMEDIATELY before invoking any non-Git mutating Engine operation
	// (including AllowOnce, category shortcut hits, and auto-approved edits).
	if writeIntent != nil {
		if err := writeIntent.Verify(ctx, eng); err != nil {
			return err.Error(), true, 0, 0
		}
		if !waitedForApproval && guard != nil && beforeToolWriteHookFromContext(ctx) == nil {
			if err := guard.CheckWrite(meta.CanonicalName, writeIntent.ResolvedWritePaths()); err != nil {
				return err.Error(), true, 0, 0
			}
		}
	}
	switch meta.CanonicalName {
	case "workspace_roots":
		if guard != nil && guard.ScopeBinding().Captured {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
			roots := guard.ScopeBinding().VisibleWorkspaceRoots()
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(map[string]any{"multi_root": len(roots) > 1, "roots": roots})
			return out, ie, 0, 0
		}
		roots, err := svc.ListWorkspaceRoots(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]any{"multi_root": len(roots) > 1, "roots": roots})
		return out, ie, 0, 0

	case "workspace_files":
		if guard != nil && guard.ScopeBinding().Captured && eng != nil {
			files, err := listFilesInAuthorizedRoots(eng, guard, str("pattern"), str("root"))
			if err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(files)
			return out, ie, 0, 0
		}
		files, err := svc.ListFiles(ctx, str("pattern"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if rootSel := strings.TrimSpace(str("root")); rootSel != "" {
			prefix := rootSel + "/"
			filtered := make([]engine.FileEntry, 0, len(files))
			for _, f := range files {
				if strings.HasPrefix(f.RelPath, prefix) {
					filtered = append(filtered, f)
				}
			}
			files = filtered
		}
		if len(files) > 300 {
			files = files[:300]
		}
		out, ie := marshalCap(files)
		return out, ie, 0, 0

	case "workspace_search":
		maxR := num("max_results")
		if maxR <= 0 || maxR > 200 {
			maxR = 200
		}
		sreq := engine.SearchRequest{
			Query:         str("query"),
			Root:          str("root"),
			FileMask:      str("file_mask"),
			Regex:         flag("regex"),
			CaseSensitive: flag("case_sensitive"),
			MaxResults:    maxR,
		}
		if guard != nil && guard.ScopeBinding().Captured {
			hits, err := searchInAuthorizedRoots(ctx, svc, eng, guard, sreq)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(hits)
			return out, ie, 0, 0
		}
		hits, err := svc.WorkspaceSearch(ctx, sreq)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(hits)
		return out, ie, 0, 0

	case "editor_context":
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		ac, err := svc.ActiveContext(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			ac = sanitizeActiveContextForGuard(eng, guard, ac)
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(ac)
		return out, ie, 0, 0

	case "editor_read":
		readPath := str("path")
		var (
			readRoot    engine.RootIdentity
			hasReadRoot bool
		)
		if guard != nil && guard.ScopeBinding().Captured {
			rID, err := authorizeGuardPath(eng, guard, readPath, "", false, false)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			readRoot = rID
			hasReadRoot = true
		} else if eng != nil && !isEmptyFSPath(readPath) {
			if rID, rErr := eng.CaptureRootIdentityForPath(readPath); rErr == nil {
				readRoot = rID
				hasReadRoot = true
			}
		}
		if eng != nil && hasReadRoot {
			absRead := readPath
			if !filepath.IsAbs(absRead) {
				if resolved, _, rErr := eng.ResolvePath(readPath); rErr == nil {
					absRead = resolved
				}
			}
			if err := eng.VerifyOpenDocumentRoot(absRead, readRoot); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		res, err := svc.ReadFile(ctx, readPath, num("start_line"), num("end_line"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
			if hasReadRoot && eng != nil {
				if err := guard.AuthorizeTargetRoot(eng, readRoot, false); err != nil {
					return err.Error(), true, 0, 0
				}
				if res != nil && !isEmptyFSPath(res.Path) {
					if err := eng.VerifyOpenDocumentRoot(res.Path, readRoot); err != nil {
						return err.Error(), true, 0, 0
					}
				}
			}
		} else if eng != nil && hasReadRoot {
			if err := eng.VerifyRootIdentity(readRoot); err != nil {
				return err.Error(), true, 0, 0
			}
			if res != nil && !isEmptyFSPath(res.Path) {
				if err := eng.VerifyOpenDocumentRoot(res.Path, readRoot); err != nil {
					return err.Error(), true, 0, 0
				}
			}
		}
		start := num("start_line")
		if start < 1 {
			start = 1
		}
		lines := strings.Split(res.Content, "\n")
		var sb strings.Builder
		fmt.Fprintf(&sb, "// %s (lines=%d, modified=%v)\n", res.RelPath, res.LineCount, res.Modified)
		for i, line := range lines {
			fmt.Fprintf(&sb, "%4d | %s\n", start+i, line)
			if sb.Len() > 24_000 {
				sb.WriteString("... [truncated; pass start_line/end_line to read more]\n")
				break
			}
		}
		return sb.String(), false, 0, 0

	case "editor_edit":
		targetPath := writeIntent.TargetPath(0, str("path"))
		res, err := svc.EditFile(ctx, engine.EditRequest{
			Path:     targetPath,
			OldText:  str("old_text"),
			NewText:  str("new_text"),
			FullFile: flag("full_file"),
			Save:     flag("save"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if directEng, ok := svc.(*engine.Engine); ok && res != nil {
			for _, h := range directEng.AgentFileHunks(res.Path) {
				added += h.NewCount
				deleted += h.OldCount
			}
		}
		out, ie := marshalCap(res)
		return out, ie, added, deleted

	case "editor_save":
		targetPath := writeIntent.TargetPath(0, str("path"))
		var err error
		if directEng, ok := svc.(*engine.Engine); ok && writeIntent != nil && len(writeIntent.Targets) > 0 && writeIntent.Targets[0].HasOpenDocOrigin {
			err = directEng.SaveFileWithOrigin(ctx, targetPath, writeIntent.Targets[0].OpenDocOrigin)
		} else {
			err = svc.SaveFile(ctx, targetPath)
		}
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"saved": targetPath})
		return out, ie, 0, 0

	case "workspace_create_file":
		targetPath := writeIntent.TargetPath(0, str("path"))
		var (
			rel string
			err error
		)
		if directEng, ok := svc.(*engine.Engine); ok && writeIntent != nil && len(writeIntent.Targets) > 0 && writeIntent.Targets[0].HasDestPrecond {
			rel, err = directEng.CreateWorkspaceFileVerified(ctx, targetPath, str("content"), writeIntent.Targets[0].DestPrecond)
		} else {
			rel, err = svc.CreateWorkspaceFile(ctx, targetPath, str("content"))
		}
		if err != nil {
			return err.Error(), true, 0, 0
		}
		lines := len(strings.Split(str("content"), "\n"))
		out, ie := marshalCap(map[string]string{"created": rel})
		return out, ie, lines, 0

	case "workspace_rename_path":
		oldTarget := writeIntent.TargetPath(0, str("old_path"))
		newTarget := writeIntent.TargetPath(1, str("new_path"))
		var (
			rel string
			err error
		)
		if directEng, ok := svc.(*engine.Engine); ok && writeIntent != nil && len(writeIntent.Targets) >= 2 &&
			writeIntent.Targets[0].HasSourcePrecond && writeIntent.Targets[1].HasDestPrecond {
			rel, err = directEng.RenameWorkspacePathVerified(ctx, oldTarget, newTarget, writeIntent.Targets[0].SourcePrecond, writeIntent.Targets[1].DestPrecond)
		} else {
			rel, err = svc.RenameWorkspacePath(ctx, oldTarget, newTarget)
		}
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"renamed": rel})
		return out, ie, 0, 0

	case "workspace_delete_path":
		targetPath := writeIntent.TargetPath(0, str("path"))
		var err error
		if directEng, ok := svc.(*engine.Engine); ok && writeIntent != nil && len(writeIntent.Targets) > 0 && writeIntent.Targets[0].HasSourcePrecond {
			err = directEng.DeleteWorkspacePathVerified(ctx, targetPath, writeIntent.Targets[0].SourcePrecond)
		} else {
			err = svc.DeleteWorkspacePath(ctx, targetPath)
		}
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"deleted": str("path")})
		return out, ie, 0, 0

	case "lsp_diagnostics":
		diagPath := str("path")
		if guard != nil && guard.ScopeBinding().Captured {
			if strings.TrimSpace(diagPath) != "" {
				if _, err := authorizeGuardPath(eng, guard, diagPath, "", false, false); err != nil {
					return err.Error(), true, 0, 0
				}
			} else if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		diags, err := svc.Diagnostics(ctx, diagPath)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			filtered := make([]engine.DiagnosticInfo, 0, len(diags))
			for _, d := range diags {
				if pathOwnedByAuthorizedRoot(eng, d.Path, validCanon, unauthCanon) {
					filtered = append(filtered, d)
				}
			}
			diags = filtered
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		if len(diags) == 0 {
			return "No diagnostics.", false, 0, 0
		}
		out, ie := marshalCap(diags)
		return out, ie, 0, 0

	case "lsp_hover":
		hoverPath := str("path")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, hoverPath, "", false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		h, err := svc.Hover(ctx, hoverPath, num("line"), num("col"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		if h == nil || h.Text == "" {
			return "No hover info.", false, 0, 0
		}
		return h.Text, false, 0, 0

	case "lsp_definition":
		defPath := str("path")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, defPath, "", false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		locs, err := svc.Definition(ctx, defPath, num("line"), num("col"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			filtered := make([]engine.LocationInfo, 0, len(locs))
			for _, l := range locs {
				if !pathInUnauthorizedWorkspaceRoot(eng, l.Path, validCanon, unauthCanon) {
					filtered = append(filtered, l)
				}
			}
			locs = filtered
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(locs)
		return out, ie, 0, 0

	case "lsp_references":
		refPath := str("path")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, refPath, "", false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		locs, err := svc.References(ctx, refPath, num("line"), num("col"), flag("include_declaration"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			filtered := make([]engine.LocationInfo, 0, len(locs))
			for _, l := range locs {
				if !pathInUnauthorizedWorkspaceRoot(eng, l.Path, validCanon, unauthCanon) {
					filtered = append(filtered, l)
				}
			}
			locs = filtered
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(locs)
		return out, ie, 0, 0

	case "lsp_symbols":
		symPath := str("path")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, symPath, "", false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		syms, err := svc.DocumentSymbols(ctx, symPath)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(syms)
		return out, ie, 0, 0

	case "lsp_workspace_symbols":
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		syms, err := svc.WorkspaceSymbols(ctx, str("query"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			filtered := make([]engine.SymbolEntry, 0, len(syms))
			for _, s := range syms {
				p := s.Signature
				if eng != nil && !filepath.IsAbs(p) {
					if abs, _, rErr := eng.ResolvePath(p); rErr == nil {
						p = abs
					}
				}
				if pathOwnedByAuthorizedRoot(eng, p, validCanon, unauthCanon) {
					filtered = append(filtered, s)
				}
			}
			syms = filtered
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(syms)
		return out, ie, 0, 0

	case "lsp_format":
		res, err := svc.FormatFile(ctx, writeIntent.TargetPath(0, str("path")))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "lsp_rename":
		files, err := svc.RenameSymbol(ctx, writeIntent.TargetPath(0, str("path")), num("line"), num("col"), str("new_name"))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]any{"updated_files": files})
		return out, ie, 0, 0

	case "go_test_run":
		rep, err := svc.RunTests(ctx, gotools.TestRequest{
			Root:     writeIntent.TargetRootDir(0, str("root")),
			Package:  str("package"),
			Run:      str("run"),
			Race:     flag("race"),
			Coverage: flag("coverage"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(rep)
		return out, ie, 0, 0

	case "go_build":
		res, err := svc.RunGoCheck(ctx, "build", str("package"), writeIntent.TargetRootDir(0, str("root")))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "go_vet":
		res, err := svc.RunGoCheck(ctx, "vet", str("package"), writeIntent.TargetRootDir(0, str("root")))
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "debug_toggle_breakpoint":
		addedBP, err := svc.ToggleBreakpoint(ctx, writeIntent.TargetPath(0, str("path")), num("line"), str("condition"), "ai")
		if err != nil {
			return err.Error(), true, 0, 0
		}
		act := "removed"
		if addedBP {
			act = "added"
		}
		return fmt.Sprintf("Breakpoint %s at %s:%d", act, str("path"), num("line")), false, 0, 0

	case "debug_list_breakpoints":
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		bps, err := svc.ListBreakpoints(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			_, validCanon, unauthCanon, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			filtered := make([]engine.Breakpoint, 0, len(bps))
			for _, bp := range bps {
				p := bp.Path
				if eng != nil && !filepath.IsAbs(p) {
					if abs, _, rErr := eng.ResolvePath(p); rErr == nil {
						p = abs
					}
				}
				if pathOwnedByAuthorizedRoot(eng, p, validCanon, unauthCanon) {
					filtered = append(filtered, bp)
				}
			}
			bps = filtered
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(bps)
		return out, ie, 0, 0

	case "debug_launch":
		snap, err := svc.DebugLaunch(ctx, dap.LaunchConfig{
			Mode:    str("mode"),
			Program: str("program"),
			WorkDir: writeIntent.TargetRootDir(0, str("root")),
			Args:    strSlice("args"),
		})
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(snap)
		return out, ie, 0, 0

	case "debug_state":
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		snap, err := svc.DebugState(ctx)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(snap)
		return out, ie, 0, 0

	case "git_status":
		if rootSel := strings.TrimSpace(str("root")); rootSel != "" {
			queryRoot := rootSel
			if guard != nil && guard.ScopeBinding().Captured {
				rID, err := authorizeGuardRootSelector(eng, guard, rootSel, false)
				if err != nil {
					return err.Error(), true, 0, 0
				}
				queryRoot = rID.RawDir
			}
			st, err := svc.GitStatus(ctx, queryRoot)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			if guard != nil {
				if err := guard.CheckRead(); err != nil {
					return err.Error(), true, 0, 0
				}
			}
			out, ie := marshalCap(st)
			return out, ie, 0, 0
		}
		if guard != nil && guard.ScopeBinding().Captured {
			visible, _, _, vErr := collectAuthorizedRootView(eng, guard)
			if vErr != nil {
				return vErr.Error(), true, 0, 0
			}
			if len(visible) == 0 {
				return fmt.Errorf("%w: turn has no admitted workspace roots", ErrSessionPolicyDrift).Error(), true, 0, 0
			}
			if len(visible) == 1 {
				st, err := svc.GitStatus(ctx, visible[0].RawDir)
				if err != nil {
					return err.Error(), true, 0, 0
				}
				if err := guard.CheckRead(); err != nil {
					return err.Error(), true, 0, 0
				}
				out, ie := marshalCap(st)
				return out, ie, 0, 0
			}
			all := make([]engine.GitRootStatus, 0, len(visible))
			for i, r := range visible {
				dir := r.RawDir
				if dir == "" {
					dir = r.CanonDir
				}
				st, err := svc.GitStatus(ctx, dir)
				if err != nil {
					return err.Error(), true, 0, 0
				}
				var snapVal engine.GitRootStatus
				snapVal.Name = r.RootID
				snapVal.Dir = dir
				snapVal.Primary = i == 0
				if st != nil {
					snapVal.Status = *st
				}
				all = append(all, snapVal)
			}
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(map[string]any{"multi_root": true, "roots": all})
			return out, ie, 0, 0
		}
		if roots, err := svc.ListWorkspaceRoots(ctx); err == nil && len(roots) > 1 {
			all, err := svc.GitStatusAll(ctx)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			out, ie := marshalCap(map[string]any{"multi_root": true, "roots": all})
			return out, ie, 0, 0
		}
		st, err := svc.GitStatus(ctx, "")
		if err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(st)
		return out, ie, 0, 0

	case "git_diff":
		diffPath, diffRoot := str("path"), str("root")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, diffPath, diffRoot, false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		res, err := svc.GitDiff(ctx, diffPath, flag("staged"), diffRoot)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(res)
		return out, ie, 0, 0

	case "git_log":
		logRoot := str("root")
		if guard != nil && guard.ScopeBinding().Captured {
			rID, err := authorizeGuardRootSelector(eng, guard, logRoot, false)
			if err != nil {
				return err.Error(), true, 0, 0
			}
			logRoot = rID.RawDir
		}
		commits, err := svc.GitLog(ctx, num("limit"), str("query"), logRoot)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(commits)
		return out, ie, 0, 0

	case "git_blame":
		blamePath, blameRoot := str("path"), str("root")
		if guard != nil && guard.ScopeBinding().Captured {
			if _, err := authorizeGuardPath(eng, guard, blamePath, blameRoot, false, false); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		lines, err := svc.GitBlame(ctx, blamePath, blameRoot)
		if err != nil {
			return err.Error(), true, 0, 0
		}
		if guard != nil {
			if err := guard.CheckRead(); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(lines)
		return out, ie, 0, 0

	case "git_stage":
		var (
			snapSessEpoch  uint64
			snapScopeEpoch uint64
			hasBrokerSnap  bool
		)
		if broker != nil && req.SessionID != "" {
			snapSessEpoch = broker.SessionEpoch(req.SessionID)
			snapScopeEpoch = broker.ScopeEpoch(req.SessionID)
			hasBrokerSnap = true
		}
		makeStagePreExecVerify := func(leases *gitStageWriteLeases) func(context.Context) error {
			return func(vctx context.Context) error {
				if err := vctx.Err(); err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if leases != nil {
					if err := leases.Verify(); err != nil {
						return err
					}
				}
				if liveToolPolicyCheckerFromContext(ctx) == nil && guard != nil {
					if err := guard.CheckRoute(true); err != nil {
						return err
					}
				}
				if guard != nil && eng != nil {
					for _, r := range stageTargetRoots {
						if err := guard.AuthorizeTargetRoot(eng, r, true); err != nil {
							return err
						}
					}
				}
				effNow, denyMsg, denied := checkLiveToolPolicy()
				if denied {
					return errors.New(denyMsg)
				}
				if !waitedForApproval && !taskServiceGuardsOperations {
					mergedNow := mergeStricterTurnRequest(effReq, effNow)
					if needNow, reasonNow := computeNeedAppr(mergedNow); needNow {
						return errors.New(reasonNow)
					}
				}
				if denyMsg, denied := checkBeforeToolWrite(); denied {
					return errors.New(denyMsg)
				}
				return nil
			}
		}
		stageFinalizeCheck := makeGuardStageFinalizeCheck(ctx, guard, broker, req.SessionID, snapSessEpoch, snapScopeEpoch, hasBrokerSnap, nil)
		if stagePlan != nil {
			switch typed := svc.(type) {
			case *scheduledToolService:
				execCtx := engine.WithGitStagePreExecVerify(ctx, makeStagePreExecVerify(nil))
				execCtx = engine.WithGitStageFinalizeCheck(execCtx, stageFinalizeCheck)
				if err := typed.ExecuteGitStagePlan(execCtx, stagePlan); err != nil {
					return err.Error(), true, 0, 0
				}
			case *engine.Engine:
				leases, err := acquireGitStageWriteLeases(effReq, stagePlan)
				if err != nil {
					return err.Error(), true, 0, 0
				}
				defer leases.Release()
				execCtx := engine.WithGitStagePreExecVerify(ctx, makeStagePreExecVerify(leases))
				execCtx = engine.WithGitStageFinalizeCheck(execCtx, stageFinalizeCheck)
				if err := typed.ExecuteGitStagePlan(execCtx, stagePlan); err != nil {
					return err.Error(), true, 0, 0
				}
			default:
				return "git_stage plan cannot execute against unsupported service", true, 0, 0
			}
		} else if stageHandle != nil {
			planner, ok := svc.(engine.GitStagePlanService)
			if !ok {
				return "git_stage plan service unavailable", true, 0, 0
			}
			execCtx := engine.WithGitStagePreExecVerify(ctx, makeStagePreExecVerify(nil))
			execCtx = engine.WithGitStageFinalizeCheck(execCtx, stageFinalizeCheck)
			if req.SessionID != "" {
				execCtx = engine.WithGitStageCallerKey(execCtx, "direct:"+req.SessionID)
			}
			if err := planner.ExecuteGitStageHandle(execCtx, stageHandle.HandleID); err != nil {
				return err.Error(), true, 0, 0
			}
		} else {
			if waitedForApproval || (needAppr && !taskServiceGuardsOperations) {
				return "git_stage requires immutable plan service for approval-bound execution", true, 0, 0
			}
			execCtx := engine.WithGitStagePreExecVerify(ctx, makeStagePreExecVerify(nil))
			execCtx = engine.WithGitStageFinalizeCheck(execCtx, stageFinalizeCheck)
			if err := svc.GitStage(execCtx, stagePaths, stageRoot); err != nil {
				return err.Error(), true, 0, 0
			}
		}
		out, ie := marshalCap(map[string]any{"staged": stagePaths})
		return out, ie, 0, 0

	case "git_commit":
		if err := svc.GitCommit(ctx, str("message"), writeIntent.TargetRootDir(0, str("root"))); err != nil {
			return err.Error(), true, 0, 0
		}
		out, ie := marshalCap(map[string]string{"committed": str("message")})
		return out, ie, 0, 0

	default:
		return fmt.Sprintf("unknown tool %q", name), true, 0, 0
	}
}

func formatApprovalPreview(meta ToolMeta, argsJSON string) string {
	var raw map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
		return strings.TrimSpace(argsJSON)
	}
	if oldT, ok := raw["old_text"].(string); ok {
		newT, _ := raw["new_text"].(string)
		var sb strings.Builder
		for i, l := range strings.Split(oldT, "\n") {
			if i >= 4 {
				sb.WriteString("  ...\n")
				break
			}
			sb.WriteString("- " + l + "\n")
		}
		for i, l := range strings.Split(newT, "\n") {
			if i >= 4 {
				sb.WriteString("  ...\n")
				break
			}
			sb.WriteString("+ " + l + "\n")
		}
		return strings.TrimSpace(sb.String())
	}
	if meta.Target != "" {
		return meta.Target
	}
	return strings.TrimSpace(argsJSON)
}
