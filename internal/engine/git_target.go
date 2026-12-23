package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"gode/internal/fsident"
	"gode/internal/git"
	"gode/internal/gitidentity"
	"gode/internal/gotools"
)

// GitTargetKind classifies the resolved filesystem/index state of one Git
// staging target at plan-preparation time.
type GitTargetKind uint8

const (
	GitTargetKindMissing GitTargetKind = iota
	GitTargetKindRegular
	GitTargetKindSymlink
	GitTargetKindDir
	GitTargetKindDeleted // Absent on disk, proven present in the target repo's Git index
)

func (k GitTargetKind) String() string {
	switch k {
	case GitTargetKindRegular:
		return "regular"
	case GitTargetKindSymlink:
		return "symlink"
	case GitTargetKindDir:
		return "dir"
	case GitTargetKindDeleted:
		return "deleted"
	default:
		return "missing"
	}
}

// GitStageTarget describes one validated, unambiguous Git staging intent.
// Workspace root selection, literal file paths, and explicit whole-repository
// staging are strictly separated so empty strings, whitespace-only non-existent
// paths, bare root aliases colliding with deleted files/symlinks, and
// "<symlink>/.." traversals can never silently stage unintended files or repos.
type GitStageTarget struct {
	Root      WorkspaceRoot
	LocalRel  string // Repo-local slash-separated literal path ("." iff WholeRepo is true)
	WholeRepo bool   // True ONLY for explicit whole-repository syntax ("." / "./" / "<root>/.")
	LeafLink  bool   // True when the resolved leaf on disk is a symlink (preserved, never followed)
	FromIndex bool   // True when matched against the owning repository's Git index (e.g. deleted entry)
}

// GitStageTargetSummary is a read-only display/inspection snapshot of one
// staging target inside an immutable GitStagePlan.
type GitStageTargetSummary struct {
	RootName       string        `json:"root_name"`
	RootDir        string        `json:"root_dir"`
	CanonDir       string        `json:"canon_dir"`
	LocalRel       string        `json:"local_rel"`
	WholeRepo      bool          `json:"whole_repo,omitempty"`
	LeafKind       GitTargetKind `json:"leaf_kind"`
	DeletedInIndex bool          `json:"deleted_in_index,omitempty"`
}

// RepoStagePlanSummary is a read-only display/inspection snapshot of one
// repository batch inside an immutable GitStagePlan.
type RepoStagePlanSummary struct {
	RootName           string                  `json:"root_name"`
	RootDir            string                  `json:"root_dir"`
	CanonDir           string                  `json:"canon_dir"`
	GitDir             string                  `json:"git_dir"`
	WorktreeInstanceID string                  `json:"worktree_instance_id,omitempty"`
	Branch             string                  `json:"branch,omitempty"`
	Detached           bool                    `json:"detached,omitempty"`
	HeadOID            string                  `json:"head_oid,omitempty"`
	Targets            []GitStageTargetSummary `json:"targets"`
}

// GitStagePlanHandle is a server-issued, caller-bound, time-limited, one-shot
// handle referencing an immutable GitStagePlan owned by the authoring service.
// Clients cannot forge, mutate, or mark a plan pre-approved via this handle.
type GitStagePlanHandle struct {
	HandleID    string                 `json:"handle_id"`
	PlanID      string                 `json:"plan_id"`
	Fingerprint string                 `json:"fingerprint"`
	Summary     string                 `json:"summary"`
	WritePaths  []string               `json:"write_paths,omitempty"`
	Repos       []RepoStagePlanSummary `json:"repos,omitempty"`
	ExpiresAt   time.Time              `json:"expires_at"`
}

type symlinkStep struct {
	linkPath  string      // exact path where os.Lstat observed the symlink
	linkInfo  os.FileInfo // os.Lstat info of the symlink itself at plan time
	rawTarget string      // exact string returned by os.Readlink(linkPath)
	inRoot    bool        // true if encountered at or after entering a workspace root
}

type workspaceRootSnap struct {
	name     string
	dir      string
	canonDir string
	dirInfo  os.FileInfo
}

type gitStageTargetPlan struct {
	localRel       string // literal slash-separated repo-local path ("." iff wholeRepo)
	wholeRepo      bool
	leafKind       GitTargetKind
	deletedInIndex bool
	leafAbs        string
	leafInfo       os.FileInfo
	leafLinkTarget string
	parentDir      string
	parentDirInfo  os.FileInfo
	symlinks       []symlinkStep
}

func (t gitStageTargetPlan) hasInRootSymlinks() bool {
	for _, s := range t.symlinks {
		if s.inRoot {
			return true
		}
	}
	return false
}

type repoStagePlan struct {
	root         WorkspaceRoot
	canonDir     string
	execIdentity gitidentity.GitExecutionIdentity
	targets      []gitStageTargetPlan
}

type targetOrderRef struct {
	repoIdx   int
	targetIdx int
}

// GitStagePlan is an immutable, unforgeable, pre-flight-validated staging plan
// created exclusively by Engine.PrepareGitStage. Approval cards, permission
// checks, and ExecuteGitStagePlan all consume the exact same plan instance so
// raw path strings are never re-parsed after approval.
type GitStagePlan struct {
	sealed       bool
	owner        *Engine
	planID       string
	fingerprint  string
	rootsVersion uint64
	rootsSnap    []workspaceRootSnap
	rootSelector string
	rawPaths     []string
	repos        []repoStagePlan // first-seen display order
	order        []targetOrderRef
	createdAt    time.Time
}

// PlanID returns the unique opaque identifier of this staging plan.
func (p *GitStagePlan) PlanID() string {
	if p == nil || !p.sealed {
		return ""
	}
	return p.planID
}

// Fingerprint returns the deterministic digest binding all repository
// identities, symlink chains, and literal staging targets in this plan.
func (p *GitStagePlan) Fingerprint() string {
	if p == nil || !p.sealed {
		return ""
	}
	return p.fingerprint
}

// RootSelector returns the original root selector passed to PrepareGitStage.
func (p *GitStagePlan) RootSelector() string {
	if p == nil || !p.sealed {
		return ""
	}
	return p.rootSelector
}

// RawPaths returns a defensive copy of the original raw paths snapshot.
func (p *GitStagePlan) RawPaths() []string {
	if p == nil || !p.sealed {
		return nil
	}
	return slices.Clone(p.rawPaths)
}

// Repos returns read-only deep copies of every repository staging batch in display order.
func (p *GitStagePlan) Repos() []RepoStagePlanSummary {
	if p == nil || !p.sealed {
		return nil
	}
	out := make([]RepoStagePlanSummary, 0, len(p.repos))
	for _, rp := range p.repos {
		ts := make([]GitStageTargetSummary, 0, len(rp.targets))
		for _, t := range rp.targets {
			ts = append(ts, GitStageTargetSummary{
				RootName:       rp.root.Name,
				RootDir:        rp.root.Dir,
				CanonDir:       rp.canonDir,
				LocalRel:       t.localRel,
				WholeRepo:      t.wholeRepo,
				LeafKind:       t.leafKind,
				DeletedInIndex: t.deletedInIndex,
			})
		}
		out = append(out, RepoStagePlanSummary{
			RootName:           rp.root.Name,
			RootDir:            rp.root.Dir,
			CanonDir:           rp.canonDir,
			GitDir:             rp.execIdentity.GitDir(),
			WorktreeInstanceID: rp.execIdentity.WorktreeInstanceID(),
			Branch:             rp.execIdentity.Branch(),
			Detached:           rp.execIdentity.IsDetached(),
			HeadOID:            rp.execIdentity.OID(),
			Targets:            ts,
		})
	}
	return out
}

// Targets returns read-only GitStageTarget descriptors in original input order.
func (p *GitStagePlan) Targets() []GitStageTarget {
	if p == nil || !p.sealed {
		return nil
	}
	out := make([]GitStageTarget, 0, len(p.order))
	for _, ref := range p.order {
		rp := p.repos[ref.repoIdx]
		t := rp.targets[ref.targetIdx]
		out = append(out, GitStageTarget{
			Root:      rp.root,
			LocalRel:  t.localRel,
			WholeRepo: t.wholeRepo,
			LeafLink:  t.leafKind == GitTargetKindSymlink,
			FromIndex: t.deletedInIndex,
		})
	}
	return out
}

// ResolvedWritePaths returns the deduplicated canonical physical paths affected
// across all repositories in this plan (for ownership and scope checks).
func (p *GitStagePlan) ResolvedWritePaths() []string {
	if p == nil || !p.sealed {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		out = append(out, path)
	}
	for _, rp := range p.repos {
		for _, t := range rp.targets {
			if t.wholeRepo || t.localRel == "" || t.localRel == "." {
				add(rp.canonDir)
			} else if t.leafAbs != "" {
				add(t.leafAbs)
			} else {
				add(joinRawDirRel(rp.canonDir, filepath.FromSlash(t.localRel)))
			}
		}
	}
	return out
}

// CanonicalRepoDirs returns the sorted, deduplicated canonical directory paths
// of all target repositories in this plan (used for deadlock-free lock order).
func (p *GitStagePlan) CanonicalRepoDirs() []string {
	if p == nil || !p.sealed {
		return nil
	}
	dirs := make([]string, 0, len(p.repos))
	for _, rp := range p.repos {
		if rp.canonDir != "" {
			dirs = append(dirs, rp.canonDir)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// ApprovalSummary formats a concise, multi-repo human-readable target summary
// listing EVERY repository and target covered by this plan.
func (p *GitStagePlan) ApprovalSummary() string {
	if p == nil || !p.sealed || len(p.repos) == 0 {
		return ""
	}
	parts := make([]string, 0, len(p.repos))
	for _, rp := range p.repos {
		items := make([]string, 0, len(rp.targets))
		for _, t := range rp.targets {
			if t.wholeRepo {
				items = append(items, ".")
			} else {
				items = append(items, t.localRel)
			}
		}
		parts = append(parts, fmt.Sprintf("%s: %s", rp.root.Name, strings.Join(items, ", ")))
	}
	return strings.Join(parts, " · ")
}

// ApprovalPreview formats a compact multi-line preview of all planned repo
// targets for the Sticky Approval Card.
func (p *GitStagePlan) ApprovalPreview() string {
	if p == nil || !p.sealed || len(p.repos) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, rp := range p.repos {
		if i > 0 {
			sb.WriteByte('\n')
		}
		headLabel := rp.execIdentity.Branch()
		if rp.execIdentity.IsDetached() {
			oid := rp.execIdentity.OID()
			if len(oid) > 8 {
				oid = oid[:8]
			}
			headLabel = "detached@" + oid
		} else if rp.execIdentity.IsUnborn() {
			headLabel = headLabel + " (unborn)"
		}
		if headLabel != "" {
			fmt.Fprintf(&sb, "[%s (%s)]", rp.root.Name, headLabel)
		} else {
			fmt.Fprintf(&sb, "[%s]", rp.root.Name)
		}
		for _, t := range rp.targets {
			label := t.localRel
			if t.wholeRepo {
				label = ". (whole repo)"
			} else if t.deletedInIndex {
				label = t.localRel + " (deleted)"
			} else if t.leafKind == GitTargetKindSymlink {
				label = t.localRel + " (symlink)"
			}
			fmt.Fprintf(&sb, "\n  + %s", label)
		}
	}
	return sb.String()
}

// SingleRepoLiteralFiles returns the single repository metadata and literal
// regular-file relative paths ONLY when the plan targets exactly one repo,
// has no whole-repo staging, no symlinks (leaf or in-root intermediate), no
// directories, and no deleted entries. Used to determine CommandGrant eligibility.
func (p *GitStagePlan) SingleRepoLiteralFiles() (rootName, rootDir, canonDir string, files []string, ok bool) {
	if p == nil || !p.sealed || len(p.repos) != 1 {
		return "", "", "", nil, false
	}
	rp := p.repos[0]
	if len(rp.targets) == 0 {
		return "", "", "", nil, false
	}
	out := make([]string, 0, len(rp.targets))
	for _, t := range rp.targets {
		if t.wholeRepo || t.localRel == "" || t.localRel == "." ||
			t.deletedInIndex || t.leafKind != GitTargetKindRegular || t.hasInRootSymlinks() {
			return "", "", "", nil, false
		}
		out = append(out, t.localRel)
	}
	return rp.root.Name, rp.root.Dir, rp.canonDir, out, true
}

func isGitPathSep(b byte) bool {
	return b == '/' || os.IsPathSeparator(b)
}

// splitRawGitPath splits raw into (volRoot, non-empty raw components preserving
// spaces and "."/"..", hasTrailingSep, isAbs) WITHOUT calling filepath.Clean or
// strings.TrimSpace.
func splitRawGitPath(raw string) (volRoot string, comps []string, hasTrailingSep bool, isAbs bool) {
	if raw == "" {
		return "", nil, false, false
	}
	isAbs = filepath.IsAbs(raw)
	start := 0
	if isAbs {
		vol := filepath.VolumeName(raw)
		start = len(vol)
		for start < len(raw) && isGitPathSep(raw[start]) {
			start++
		}
		volRoot = raw[:start]
	}
	if len(raw) > start && isGitPathSep(raw[len(raw)-1]) {
		hasTrailingSep = true
	}
	for i := start; i < len(raw); {
		for i < len(raw) && isGitPathSep(raw[i]) {
			i++
		}
		if i >= len(raw) {
			break
		}
		j := i
		for j < len(raw) && !isGitPathSep(raw[j]) {
			j++
		}
		comps = append(comps, raw[i:j])
		i = j
	}
	return volRoot, comps, hasTrailingSep, isAbs
}

func popRawGitParent(cur string) string {
	vol := filepath.VolumeName(cur)
	rootEnd := len(vol)
	for rootEnd < len(cur) && isGitPathSep(cur[rootEnd]) {
		rootEnd++
	}
	end := len(cur)
	for end > rootEnd && isGitPathSep(cur[end-1]) {
		end--
	}
	if end <= rootEnd {
		return cur[:rootEnd]
	}
	sep := end - 1
	for sep >= rootEnd && !isGitPathSep(cur[sep]) {
		sep--
	}
	if sep < rootEnd {
		return cur[:rootEnd]
	}
	for sep > rootEnd && isGitPathSep(cur[sep-1]) {
		sep--
	}
	return cur[:sep]
}

type walkQueueItem struct {
	name                string
	endSymlink          bool
	requireDirAtEnd     bool
	mustCompleteReentry bool
	fromSymlink         bool
}

func hasRemainingPathComps(queue []walkQueueItem) bool {
	for _, item := range queue {
		if !item.endSymlink {
			return true
		}
	}
	return false
}

func joinSlashRel(base, leaf string) string {
	if base == "" {
		return leaf
	}
	return base + "/" + leaf
}

type gitWalkResult struct {
	Root           WorkspaceRoot
	CanonRoot      string
	LocalRel       string // Slash-separated repo-local literal path; "" if path ended at root dir itself
	LeafKind       GitTargetKind
	LeafInfo       os.FileInfo
	LeafLinkTarget string
	LeafAbs        string
	LeafLink       bool
	FromIndex      bool
	HasLeaf        bool
	UsedDotDot     bool
	UsedSymlink    bool
	ParentDir      string
	ParentDirInfo  os.FileInfo
	Symlinks       []symlinkStep
}

// walkGitPath is the single unified per-component path walker shared across
// Git staging and Git target resolution. Symlink targets are expanded onto the
// front of the exact same pending component queue (never pre-cleaned or walked
// by a separate helper), enforcing:
//   - Every component with ANY remaining component (including '.', '..', or a
//     trailing separator) MUST be an actual directory (verified via os.Lstat).
//   - Only the true final leaf (no remaining components, no trailing separator)
//     preserves leaf symlink semantics via os.Lstat (including dangling links).
//   - Relative symlink targets resolve from the symlink's parent directory;
//     absolute symlink targets must stay strictly on the ancestor chain down to
//     the selected root and re-enter it without using '..' or crossing other roots.
//   - Non-existent intermediate components are only allowed with no '..'
//     traversal (and must later be proven present in the target repo's Git index).
func (e *Engine) walkGitPath(
	ctx context.Context,
	roots []WorkspaceRoot,
	canonRoots []string,
	targetFilter *WorkspaceRoot,
	startRootIdx int, // >=0 for relative walk starting at roots[startRootIdx], <0 for absolute walk
	rawPath string,
	origArg string,
) (gitWalkResult, error) {
	matchOwner := func(dir string) (int, string, bool) {
		bestIdx := -1
		bestRel := ""
		bestLen := -1
		for i, cr := range canonRoots {
			if cr == "" {
				continue
			}
			if rel, ok := pathWithinDir(cr, dir); ok {
				if len(cr) > bestLen {
					bestIdx = i
					bestRel = rel
					bestLen = len(cr)
				}
			}
		}
		if bestIdx < 0 {
			return -1, "", false
		}
		return bestIdx, bestRel, true
	}

	volRoot, comps, hasTrailingSep, isAbs := splitRawGitPath(rawPath)
	var cur string
	var curInfo os.FileInfo
	anchoredIdx := -1
	if startRootIdx >= 0 {
		if startRootIdx >= len(canonRoots) || canonRoots[startRootIdx] == "" {
			return gitWalkResult{}, fmt.Errorf("workspace root %q cannot be resolved physically", roots[startRootIdx].Name)
		}
		cur = canonRoots[startRootIdx]
		info, err := fsident.Stat(cur)
		if err != nil || !info.IsDir() {
			return gitWalkResult{}, fmt.Errorf("workspace root %q is not an accessible directory", roots[startRootIdx].Name)
		}
		curInfo = info
		anchoredIdx = startRootIdx
	} else {
		if !isAbs || volRoot == "" {
			return gitWalkResult{}, fmt.Errorf("path %q is outside registered workspace roots", origArg)
		}
		cur = volRoot
		info, err := fsident.Stat(cur)
		if err != nil || !info.IsDir() {
			return gitWalkResult{}, fmt.Errorf("root volume %q is not an accessible directory", volRoot)
		}
		curInfo = info
		if idx, _, ok := matchOwner(cur); ok {
			anchoredIdx = idx
		}
	}

	queue := make([]walkQueueItem, 0, len(comps))
	for _, c := range comps {
		queue = append(queue, walkQueueItem{name: c})
	}

	hops := 0
	usedDotDot := false
	usedDotDotInRoot := false
	usedSymlink := false
	awaitingReentry := false
	var symlinks []symlinkStep
	var missingTail []string

	checkStillInsideAnchored := func(nextDir string, via string) error {
		if anchoredIdx < 0 {
			return nil
		}
		if _, ok := pathWithinDir(canonRoots[anchoredIdx], nextDir); !ok {
			if otherIdx, _, okOther := matchOwner(nextDir); okOther {
				return fmt.Errorf("path %q crosses workspace roots via %s (%q -> %q)", origArg, via, roots[anchoredIdx].Name, roots[otherIdx].Name)
			}
			return fmt.Errorf("path %q escapes workspace root %q via %s", origArg, roots[anchoredIdx].Name, via)
		}
		if ownerIdx, _, okOwner := matchOwner(nextDir); !okOwner || ownerIdx != anchoredIdx {
			if okOwner {
				return fmt.Errorf("path %q crosses workspace roots via %s (%q -> %q)", origArg, via, roots[anchoredIdx].Name, roots[ownerIdx].Name)
			}
			return fmt.Errorf("path %q escapes workspace root %q via %s", origArg, roots[anchoredIdx].Name, via)
		}
		return nil
	}

	var (
		hasLeaf        bool
		leafKind       GitTargetKind
		leafInfo       os.FileInfo
		leafLinkTarget string
		leafAbs        string
		leafLocalRel   string
		parentDir      string
		parentDirInfo  os.FileInfo
		finishedLeaf   bool
	)

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		if item.endSymlink {
			if len(missingTail) > 0 {
				return gitWalkResult{}, fmt.Errorf("path %q traverses symlink to missing directory", origArg)
			}
			if item.mustCompleteReentry && awaitingReentry {
				return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q via symlink", origArg, roots[anchoredIdx].Name)
			}
			// cur is guaranteed to be a verified directory whenever len(missingTail) == 0.
			continue
		}

		comp := item.name
		if comp == "" {
			continue
		}
		hasMore := hasRemainingPathComps(queue)

		// Once we entered a non-existent intermediate subtree inside the root,
		// disallow any '.' or '..' traversal; remaining literal segments are
		// collected verbatim and must be proven present in the target Git index.
		if len(missingTail) > 0 {
			if comp == ".." || comp == "." {
				return gitWalkResult{}, fmt.Errorf("path %q traverses %q through missing directory", origArg, comp)
			}
			missingTail = append(missingTail, comp)
			continue
		}

		if comp == "." {
			// cur is already a verified directory.
			continue
		}

		if comp == ".." {
			if awaitingReentry {
				return gitWalkResult{}, fmt.Errorf("path %q traverses '..' outside workspace root %q via symlink", origArg, roots[anchoredIdx].Name)
			}
			usedDotDot = true
			if anchoredIdx >= 0 {
				usedDotDotInRoot = true
			}
			cur = popRawGitParent(cur)
			info, statErr := fsident.Stat(cur)
			if statErr != nil || !info.IsDir() {
				return gitWalkResult{}, fmt.Errorf("path %q parent directory is inaccessible", origArg)
			}
			curInfo = info
			if err := checkStillInsideAnchored(cur, "'..'"); err != nil {
				return gitWalkResult{}, err
			}
			continue
		}

		next := joinRawDirRel(cur, comp)
		fi, err := fsident.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				if anchoredIdx < 0 || awaitingReentry {
					return gitWalkResult{}, fmt.Errorf("path %q is outside registered workspace roots", origArg)
				}
				if hasMore {
					if usedDotDotInRoot {
						return gitWalkResult{}, fmt.Errorf("path %q traverses non-existent component %q after '..'", origArg, comp)
					}
					missingTail = append(missingTail, comp)
					continue
				}
				parentRel, ok := pathWithinDir(canonRoots[anchoredIdx], cur)
				if !ok {
					return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
				}
				hasLeaf = true
				leafKind = GitTargetKindMissing
				leafAbs = next
				leafLocalRel = joinSlashRel(parentRel, comp)
				parentDir = cur
				parentDirInfo = curInfo
				finishedLeaf = true
				break
			}
			return gitWalkResult{}, err
		}

		// Symlink node.
		if fi.Mode()&os.ModeSymlink != 0 {
			if !hasMore {
				if hasTrailingSep {
					return gitWalkResult{}, fmt.Errorf("path %q traverses symlink with trailing separator", origArg)
				}
				if anchoredIdx < 0 || awaitingReentry {
					return gitWalkResult{}, fmt.Errorf("path %q is outside registered workspace roots", origArg)
				}
				linkTarget, rErr := os.Readlink(next)
				if rErr != nil {
					return gitWalkResult{}, rErr
				}
				parentRel, ok := pathWithinDir(canonRoots[anchoredIdx], cur)
				if !ok {
					return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
				}
				hasLeaf = true
				leafKind = GitTargetKindSymlink
				leafInfo = fi
				leafLinkTarget = linkTarget
				leafAbs = next
				leafLocalRel = joinSlashRel(parentRel, comp)
				parentDir = cur
				parentDirInfo = curInfo
				finishedLeaf = true
				break
			}

			// Intermediate symlink: expand onto the front of the unified queue!
			usedSymlink = true
			hops++
			if hops > 40 {
				return gitWalkResult{}, fmt.Errorf("path %q has too many symlink levels", origArg)
			}
			linkTarget, rErr := os.Readlink(next)
			if rErr != nil {
				return gitWalkResult{}, rErr
			}
			if linkTarget == "" {
				return gitWalkResult{}, fmt.Errorf("path %q has empty symlink target", origArg)
			}
			symlinks = append(symlinks, symlinkStep{
				linkPath:  next,
				linkInfo:  fi,
				rawTarget: linkTarget,
				inRoot:    anchoredIdx >= 0 && !awaitingReentry,
			})
			tVol, tComps, tTrailSep, tAbs := splitRawGitPath(linkTarget)
			mustComplete := false
			if tAbs {
				if tVol == "" {
					return gitWalkResult{}, fmt.Errorf("path %q has invalid absolute symlink target %q", origArg, linkTarget)
				}
				volInfo, vErr := os.Stat(tVol)
				if vErr != nil || !volInfo.IsDir() {
					return gitWalkResult{}, fmt.Errorf("path %q symlink volume %q is inaccessible", origArg, tVol)
				}
				cur = tVol
				curInfo = volInfo
				if anchoredIdx >= 0 && !awaitingReentry {
					// If the anchored root itself IS tVol (practically never), we're already inside it.
					if rel, ok := pathWithinDir(tVol, canonRoots[anchoredIdx]); !ok || rel != "" {
						awaitingReentry = true
						mustComplete = true
					}
				}
			}
			expanded := make([]walkQueueItem, 0, len(tComps)+1)
			for _, tc := range tComps {
				expanded = append(expanded, walkQueueItem{
					name:        tc,
					fromSymlink: true,
				})
			}
			expanded = append(expanded, walkQueueItem{
				endSymlink:          true,
				requireDirAtEnd:     tTrailSep,
				mustCompleteReentry: mustComplete,
				fromSymlink:         true,
			})
			queue = append(expanded, queue...)
			continue
		}

		// Non-directory (regular file, FIFO, socket, device, etc.).
		if !fi.IsDir() {
			// CRITICAL INVARIANT (P0-5): If ANY component remains (including
			// '..', '.', or a trailing separator), this node MUST be a directory!
			if hasMore || hasTrailingSep {
				return gitWalkResult{}, fmt.Errorf("path %q traverses non-directory component %q", origArg, comp)
			}
			if anchoredIdx < 0 || awaitingReentry {
				return gitWalkResult{}, fmt.Errorf("path %q is outside registered workspace roots", origArg)
			}
			parentRel, ok := pathWithinDir(canonRoots[anchoredIdx], cur)
			if !ok {
				return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
			}
			hasLeaf = true
			leafKind = GitTargetKindRegular
			leafInfo = fi
			leafAbs = next
			leafLocalRel = joinSlashRel(parentRel, comp)
			parentDir = cur
			parentDirInfo = curInfo
			finishedLeaf = true
			break
		}

		// Verified directory node (fi.IsDir() == true).
		if awaitingReentry {
			wantRoot := canonRoots[anchoredIdx]
			relToWant, okAnc := pathWithinDir(next, wantRoot)
			if !okAnc {
				if otherIdx, _, okOther := matchOwner(next); okOther && otherIdx != anchoredIdx {
					return gitWalkResult{}, fmt.Errorf("path %q crosses workspace roots via symlink (%q -> %q)", origArg, roots[anchoredIdx].Name, roots[otherIdx].Name)
				}
				return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q via symlink", origArg, roots[anchoredIdx].Name)
			}
			cur = next
			curInfo = fi
			if relToWant == "" {
				// Re-entered the exact selected root cleanly along its ancestor chain.
				awaitingReentry = false
			}
			continue
		}

		prevDir := cur
		prevInfo := curInfo
		cur = next
		curInfo = fi

		if anchoredIdx < 0 {
			if idx, relInOwner, ok := matchOwner(cur); ok {
				anchoredIdx = idx
				if !hasMore {
					if relInOwner != "" {
						hasLeaf = true
						leafKind = GitTargetKindDir
						leafInfo = fi
						leafAbs = cur
						leafLocalRel = relInOwner
						parentDir = prevDir
						parentDirInfo = prevInfo
						finishedLeaf = true
					}
				}
			}
			continue
		}

		ownerIdx, relInOwner, okOwner := matchOwner(cur)
		if !okOwner {
			return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
		}
		if ownerIdx != anchoredIdx {
			// Normal downward descent (no symlink, no '..') into a nested registered root.
			if _, isNested := pathWithinDir(canonRoots[anchoredIdx], canonRoots[ownerIdx]); isNested && !item.fromSymlink && !usedDotDotInRoot {
				if targetFilter != nil && !sameCanonicalRootDir(roots[ownerIdx].Dir, targetFilter.Dir) {
					return gitWalkResult{}, fmt.Errorf("path %q belongs to nested workspace root %q, outside %q", origArg, roots[ownerIdx].Name, targetFilter.Name)
				}
				anchoredIdx = ownerIdx
			} else {
				return gitWalkResult{}, fmt.Errorf("path %q crosses workspace roots (%q -> %q)", origArg, roots[anchoredIdx].Name, roots[ownerIdx].Name)
			}
		}
		if !hasMore {
			if relInOwner != "" {
				hasLeaf = true
				leafKind = GitTargetKindDir
				leafInfo = fi
				leafAbs = cur
				leafLocalRel = relInOwner
				parentDir = prevDir
				parentDirInfo = prevInfo
				finishedLeaf = true
			}
		}
	}

	if anchoredIdx < 0 || awaitingReentry {
		return gitWalkResult{}, fmt.Errorf("path %q is outside registered workspace roots", origArg)
	}
	if targetFilter != nil && !sameCanonicalRootDir(roots[anchoredIdx].Dir, targetFilter.Dir) {
		return gitWalkResult{}, fmt.Errorf("path %q is outside workspace root %q", origArg, targetFilter.Name)
	}

	if len(missingTail) > 0 {
		parentRel, ok := pathWithinDir(canonRoots[anchoredIdx], cur)
		if !ok {
			return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
		}
		tail := strings.Join(missingTail, "/")
		localRel := joinSlashRel(parentRel, tail)
		return gitWalkResult{
			Root:          roots[anchoredIdx],
			CanonRoot:     canonRoots[anchoredIdx],
			LocalRel:      localRel,
			LeafKind:      GitTargetKindMissing,
			LeafAbs:       joinRawDirRel(cur, filepath.FromSlash(tail)),
			HasLeaf:       true,
			UsedDotDot:    usedDotDot,
			UsedSymlink:   usedSymlink,
			ParentDir:     cur,
			ParentDirInfo: curInfo,
			Symlinks:      symlinks,
		}, nil
	}

	if finishedLeaf {
		return gitWalkResult{
			Root:           roots[anchoredIdx],
			CanonRoot:      canonRoots[anchoredIdx],
			LocalRel:       leafLocalRel,
			LeafKind:       leafKind,
			LeafInfo:       leafInfo,
			LeafLinkTarget: leafLinkTarget,
			LeafAbs:        leafAbs,
			LeafLink:       leafKind == GitTargetKindSymlink,
			HasLeaf:        hasLeaf,
			UsedDotDot:     usedDotDot,
			UsedSymlink:    usedSymlink,
			ParentDir:      parentDir,
			ParentDirInfo:  parentDirInfo,
			Symlinks:       symlinks,
		}, nil
	}

	parentRel, ok := pathWithinDir(canonRoots[anchoredIdx], cur)
	if !ok {
		return gitWalkResult{}, fmt.Errorf("path %q escapes workspace root %q", origArg, roots[anchoredIdx].Name)
	}
	return gitWalkResult{
		Root:          roots[anchoredIdx],
		CanonRoot:     canonRoots[anchoredIdx],
		LocalRel:      parentRel,
		LeafKind:      GitTargetKindDir,
		LeafInfo:      curInfo,
		LeafAbs:       cur,
		HasLeaf:       false,
		UsedDotDot:    usedDotDot,
		UsedSymlink:   usedSymlink,
		ParentDir:     cur,
		ParentDirInfo: curInfo,
		Symlinks:      symlinks,
	}, nil
}

func stripLeadingDotSlashRaw(p string) string {
	for {
		if strings.HasPrefix(p, "./") {
			p = p[2:]
			continue
		}
		if os.PathSeparator != '/' && strings.HasPrefix(p, "."+string(os.PathSeparator)) {
			p = p[2:]
			continue
		}
		break
	}
	return p
}

func isExplicitDotWholeRepo(p string) bool {
	return p == "." || p == "./" || (os.PathSeparator != '/' && p == "."+string(os.PathSeparator))
}

// entryExistsOnDiskOrIndex checks whether localRel exists literally in repoDir's
// working tree or Git index. When strictGitErrors is true, real Git index query
// errors are propagated instead of being conflated with "not found".
func entryExistsOnDiskOrIndex(ctx context.Context, repoDir, localRel string, strictGitErrors bool) (onDisk bool, inIndex bool, leafLink bool, err error) {
	if localRel == "" {
		return false, false, false, nil
	}
	if fi, lErr := os.Lstat(joinRawDirRel(repoDir, filepath.FromSlash(localRel))); lErr == nil {
		return true, false, fi.Mode()&os.ModeSymlink != 0, nil
	} else if !os.IsNotExist(lErr) && strictGitErrors {
		return false, false, false, lErr
	}
	if !gitidentity.HasRepoEntry(repoDir) {
		return false, false, false, nil
	}
	ok, idxErr := git.NewRepoAtDir(repoDir).HasIndexEntry(ctx, localRel)
	if idxErr != nil {
		if strictGitErrors {
			return false, false, false, fmt.Errorf("query Git index for %q in %q: %w", localRel, repoDir, idxErr)
		}
		return false, false, false, nil
	}
	return false, ok, false, nil
}

// ValidateGitStagePaths enforces strict non-empty, NUL-free path input validation.
func ValidateGitStagePaths(paths []string) error {
	if len(paths) == 0 {
		return errors.New("paths must not be empty")
	}
	for i, p := range paths {
		if p == "" {
			return fmt.Errorf("git_stage paths[%d] must not be empty", i)
		}
		if strings.ContainsRune(p, '\x00') {
			return fmt.Errorf("git_stage paths[%d] contains invalid NUL byte", i)
		}
	}
	return nil
}

func newOpaqueStageID(prefix string) string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return prefix + "-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%s-%d", prefix, atomicStagePlanSeq.Add(1))
}

var atomicStagePlanSeq atomic.Uint64

func computeGitStagePlanFingerprint(p *GitStagePlan) string {
	h := sha256.New()
	fmt.Fprintf(h, "v1\x00rootsVer=%d\x00sel=%s\x00", p.rootsVersion, p.rootSelector)
	for _, rp := range p.repos {
		fmt.Fprintf(h, "repo=%s\x00canon=%s\x00gitdir=%s\x00common=%s\x00wt=%s\x00state=%d\x00sym=%s\x00oid=%s\x00",
			rp.root.Name, rp.canonDir, rp.execIdentity.GitDir(), rp.execIdentity.CommonDir(),
			rp.execIdentity.WorktreeInstanceID(), rp.execIdentity.HeadState(),
			rp.execIdentity.SymbolicRef(), rp.execIdentity.OID())
		for _, t := range rp.targets {
			fmt.Fprintf(h, "t=%s\x00whole=%t\x00kind=%d\x00del=%t\x00link=%s\x00",
				t.localRel, t.wholeRepo, t.leafKind, t.deletedInIndex, t.leafLinkTarget)
			for _, s := range t.symlinks {
				fmt.Fprintf(h, "sym=%s->%s\x00", s.linkPath, s.rawTarget)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PrepareGitStage validates all input paths, resolves every target through the
// unified per-component physical walker, snapshots every repository's
// GitExecutionIdentity and intermediate symlink chains, verifies existence on
// disk or in each repo's Git index, and runs read-only pre-flight checks across
// ALL repositories BEFORE any Git index is mutated.
func (e *Engine) PrepareGitStage(ctx context.Context, rootSelector string, paths []string) (*GitStagePlan, error) {
	if e == nil {
		return nil, errors.New("workspace engine is not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.ContainsRune(rootSelector, '\x00') {
		return nil, fmt.Errorf("invalid workspace root selector %q", rootSelector)
	}
	if err := ValidateGitStagePaths(paths); err != nil {
		return nil, err
	}

	roots, rootsVer := e.workspaceRootsWithVersion()
	if len(roots) == 0 {
		return nil, errors.New("workspace has no root directory")
	}
	canonRoots := make([]string, len(roots))
	rootsSnap := make([]workspaceRootSnap, len(roots))
	for i, r := range roots {
		c, ok := canonicalizePathWithAncestors(r.Dir)
		if ok {
			canonRoots[i] = c
		}
		info, _ := fsident.Stat(r.Dir)
		rootsSnap[i] = workspaceRootSnap{
			name:     r.Name,
			dir:      r.Dir,
			canonDir: c,
			dirInfo:  info,
		}
	}

	var targetFilter *WorkspaceRoot
	targetIdx := -1
	if rootSelector != "" {
		if strings.TrimSpace(rootSelector) == "" {
			found := false
			for i, r := range roots {
				if r.Name == rootSelector {
					t := r
					targetFilter = &t
					targetIdx = i
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("invalid workspace root selector %q", rootSelector)
			}
		} else {
			t, err := e.ResolveWorkspaceRoot(rootSelector)
			if err != nil {
				return nil, err
			}
			targetFilter = &t
			for i, r := range roots {
				if sameCanonicalRootDir(r.Dir, t.Dir) {
					targetIdx = i
					break
				}
			}
			if targetIdx < 0 {
				return nil, fmt.Errorf("workspace root %q is not attached", rootSelector)
			}
		}
	}

	findRootByAlias := func(name string) int {
		for i, r := range roots {
			if r.Name == name {
				return i
			}
		}
		return -1
	}

	repoByCanon := make(map[string]int)
	var repos []repoStagePlan
	var order []targetOrderRef

	addPlannedTarget := func(root WorkspaceRoot, canonDir string, tp gitStageTargetPlan) error {
		if canonDir == "" {
			c, ok := canonicalizePathWithAncestors(root.Dir)
			if !ok || c == "" {
				return fmt.Errorf("workspace root %q cannot be resolved physically", root.Name)
			}
			canonDir = c
		}
		rIdx, ok := repoByCanon[canonDir]
		if !ok {
			rIdx = len(repos)
			repoByCanon[canonDir] = rIdx
			repos = append(repos, repoStagePlan{
				root:     root,
				canonDir: canonDir,
			})
		}
		tIdx := len(repos[rIdx].targets)
		repos[rIdx].targets = append(repos[rIdx].targets, tp)
		order = append(order, targetOrderRef{repoIdx: rIdx, targetIdx: tIdx})
		return nil
	}

	addWalkTarget := func(rawPath string, wr gitWalkResult) error {
		if !wr.HasLeaf || wr.LocalRel == "" {
			return fmt.Errorf("refusing to expand path %q to whole-repository staging in %q; pass \".\" explicitly", rawPath, wr.Root.Name)
		}
		return addPlannedTarget(wr.Root, wr.CanonRoot, gitStageTargetPlan{
			localRel:       wr.LocalRel,
			wholeRepo:      false,
			leafKind:       wr.LeafKind,
			deletedInIndex: wr.FromIndex,
			leafAbs:        wr.LeafAbs,
			leafInfo:       wr.LeafInfo,
			leafLinkTarget: wr.LeafLinkTarget,
			parentDir:      wr.ParentDir,
			parentDirInfo:  wr.ParentDirInfo,
			symlinks:       wr.Symlinks,
		})
	}

	addWholeRepoTarget := func(ownerIdx int) error {
		owner := roots[ownerIdx]
		return addPlannedTarget(owner, canonRoots[ownerIdx], gitStageTargetPlan{
			localRel:  ".",
			wholeRepo: true,
			leafKind:  GitTargetKindDir,
		})
	}

	for _, rawPath := range paths {
		// 1. Explicit whole-repository "." or "./".
		if isExplicitDotWholeRepo(rawPath) {
			ownerIdx := 0
			if targetIdx >= 0 {
				ownerIdx = targetIdx
			}
			if err := addWholeRepoTarget(ownerIdx); err != nil {
				return nil, err
			}
			continue
		}

		// 2. Pure-whitespace path (e.g. " "): walk literally inside target repo.
		if strings.TrimSpace(rawPath) == "" {
			ownerIdx := 0
			if targetIdx >= 0 {
				ownerIdx = targetIdx
			}
			wr, err := e.walkGitPath(ctx, roots, canonRoots, targetFilter, ownerIdx, rawPath, rawPath)
			if err != nil {
				return nil, err
			}
			if err := addWalkTarget(rawPath, wr); err != nil {
				return nil, err
			}
			continue
		}

		// 3. Absolute path: walk physically component-by-component.
		if filepath.IsAbs(rawPath) {
			wr, err := e.walkGitPath(ctx, roots, canonRoots, targetFilter, -1, rawPath, rawPath)
			if err != nil {
				return nil, err
			}
			if err := addWalkTarget(rawPath, wr); err != nil {
				return nil, err
			}
			continue
		}

		// 4. Relative path with explicit root selector.
		if targetFilter != nil {
			relRaw := stripLeadingDotSlashRaw(rawPath)
			if relRaw == "" {
				return nil, fmt.Errorf("refusing to expand path %q to whole-repository staging in %q; pass \".\" explicitly", rawPath, targetFilter.Name)
			}
			if isExplicitDotWholeRepo(relRaw) {
				if err := addWholeRepoTarget(targetIdx); err != nil {
					return nil, err
				}
				continue
			}
			slash := filepath.ToSlash(relRaw)
			if idx := strings.IndexByte(slash, '/'); idx >= 0 {
				head := slash[:idx]
				rest := slash[idx+1:]
				if head == targetFilter.Name {
					onDisk, inIdx, _, checkErr := entryExistsOnDiskOrIndex(ctx, targetFilter.Dir, head, true)
					if checkErr != nil {
						return nil, checkErr
					}
					if !onDisk && !inIdx {
						if isExplicitDotWholeRepo(rest) {
							if err := addWholeRepoTarget(targetIdx); err != nil {
								return nil, err
							}
							continue
						}
						if rest == "" {
							return nil, fmt.Errorf("refusing to expand path %q to whole-repository staging in %q; pass \".\" explicitly", rawPath, targetFilter.Name)
						}
						relRaw = filepath.FromSlash(rest)
					}
				} else if otherIdx := findRootByAlias(head); otherIdx >= 0 && otherIdx != targetIdx {
					onDisk, inIdx, _, checkErr := entryExistsOnDiskOrIndex(ctx, targetFilter.Dir, head, true)
					if checkErr != nil {
						return nil, checkErr
					}
					if !onDisk && !inIdx {
						return nil, fmt.Errorf("path %q belongs to workspace root %q, outside %q", rawPath, roots[otherIdx].Name, targetFilter.Name)
					}
				}
			} else if aliasIdx := findRootByAlias(slash); aliasIdx >= 0 {
				onDisk, inIdx, _, checkErr := entryExistsOnDiskOrIndex(ctx, targetFilter.Dir, slash, true)
				if checkErr != nil {
					return nil, checkErr
				}
				if !onDisk && !inIdx {
					if aliasIdx == targetIdx {
						return nil, fmt.Errorf("path %q does not exist in %q; pass \".\" explicitly to stage the whole repository", rawPath, targetFilter.Name)
					}
					return nil, fmt.Errorf("path %q matches workspace root alias %q and does not exist in %q", rawPath, roots[aliasIdx].Name, targetFilter.Name)
				}
			}

			wr, err := e.walkGitPath(ctx, roots, canonRoots, targetFilter, targetIdx, relRaw, rawPath)
			if err != nil {
				return nil, err
			}
			if err := addWalkTarget(rawPath, wr); err != nil {
				return nil, err
			}
			continue
		}

		// 5. Relative path with NO explicit root selector.
		relRaw := stripLeadingDotSlashRaw(rawPath)
		if relRaw == "" {
			return nil, fmt.Errorf("refusing to expand path %q to whole-repository staging in %q; pass \".\" explicitly", rawPath, roots[0].Name)
		}
		if isExplicitDotWholeRepo(relRaw) {
			if err := addWholeRepoTarget(0); err != nil {
				return nil, err
			}
			continue
		}
		slash := filepath.ToSlash(relRaw)
		idx := strings.IndexByte(slash, '/')
		if idx < 0 {
			// Bare single-segment name: ALWAYS interpreted in roots[0] first (working
			// tree OR Git index). Never silently expand a bare root alias to another
			// repo's whole-repository staging.
			if aliasIdx := findRootByAlias(slash); aliasIdx >= 0 {
				onDisk, inIdx, _, checkErr := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, slash, true)
				if checkErr != nil {
					return nil, checkErr
				}
				if !onDisk && !inIdx {
					return nil, fmt.Errorf("ambiguous bare path %q matches workspace root alias %q and does not exist in %q; pass root=%q with paths=[\".\"] to stage that repository", rawPath, roots[aliasIdx].Name, roots[0].Name, roots[aliasIdx].Name)
				}
			}
			wr, err := e.walkGitPath(ctx, roots, canonRoots, nil, 0, relRaw, rawPath)
			if err != nil {
				return nil, err
			}
			if err := addWalkTarget(rawPath, wr); err != nil {
				return nil, err
			}
			continue
		}

		// Multi-segment relative path "<head>/<rest>".
		head := slash[:idx]
		rest := slash[idx+1:]
		startIdx := 0
		walkRel := relRaw
		var scopeFilter *WorkspaceRoot
		if aliasIdx := findRootByAlias(head); aliasIdx >= 0 && (len(roots) > 1 || aliasIdx == 0) {
			primaryOnDisk, primarySubInIdx, _, checkErr := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, slash, true)
			if checkErr != nil {
				return nil, checkErr
			}
			primaryHeadOnDisk, _, _, headErr := entryExistsOnDiskOrIndex(ctx, roots[0].Dir, head, true)
			if headErr != nil {
				return nil, headErr
			}
			if !primaryOnDisk && !primarySubInIdx && !primaryHeadOnDisk {
				if isExplicitDotWholeRepo(rest) {
					if err := addWholeRepoTarget(aliasIdx); err != nil {
						return nil, err
					}
					continue
				}
				if rest == "" {
					return nil, fmt.Errorf("refusing to expand path %q to whole-repository staging in %q; pass %q or root=%q with paths=[\".\"]", rawPath, roots[aliasIdx].Name, head+"/.", roots[aliasIdx].Name)
				}
				startIdx = aliasIdx
				walkRel = filepath.FromSlash(rest)
				rCopy := roots[aliasIdx]
				scopeFilter = &rCopy
			} else if aliasIdx > 0 && primaryHeadOnDisk && rest != "" {
				if fi, lErr := os.Lstat(joinRawDirRel(roots[0].Dir, head)); lErr == nil && (fi.IsDir() || fi.Mode()&os.ModeSymlink != 0) {
					// Walk in primary root; symlinks crossing into roots[aliasIdx] are rejected by walkGitPath.
				} else {
					if isExplicitDotWholeRepo(rest) {
						if err := addWholeRepoTarget(aliasIdx); err != nil {
							return nil, err
						}
						continue
					}
					startIdx = aliasIdx
					walkRel = filepath.FromSlash(rest)
					rCopy := roots[aliasIdx]
					scopeFilter = &rCopy
				}
			}
		}

		wr, err := e.walkGitPath(ctx, roots, canonRoots, scopeFilter, startIdx, walkRel, rawPath)
		if err != nil {
			return nil, err
		}
		if err := addWalkTarget(rawPath, wr); err != nil {
			return nil, err
		}
	}

	if len(repos) == 0 {
		return nil, errors.New("git_stage resolved zero targets")
	}

	// Full Multi-Repo Static Pre-Flight:
	//  1. Capture authoritative GitExecutionIdentity (StagePrep) for EVERY repo.
	//  2. Batch-verify every missing target exists in that repo's Git index
	//     (including deleted directory descendants), propagating real Git errors.
	//  3. Run read-only `git add --dry-run` per repo to catch ignored/invalid
	//     pathspecs across ALL repos BEFORE mutating ANY index.
	for i := range repos {
		rp := &repos[i]
		execID, err := gitidentity.CaptureExecutionIdentity(rp.root.Dir, gitidentity.StagePrep, false)
		if err != nil {
			return nil, fmt.Errorf("verify Git repository identity for %q: %w", rp.root.Name, err)
		}
		if !execID.Active() || !execID.HasGit() {
			return nil, fmt.Errorf("workspace root %q (%s) is not a Git repository", rp.root.Name, rp.root.Dir)
		}
		if execID.CanonDir() != rp.canonDir {
			return nil, fmt.Errorf("workspace root %q canonical path changed during planning (%q -> %q)", rp.root.Name, rp.canonDir, execID.CanonDir())
		}
		rp.execIdentity = execID

		repo := git.NewRepoAtDir(rp.canonDir)
		var missingRels []string
		for _, t := range rp.targets {
			if !t.wholeRepo && t.leafKind == GitTargetKindMissing {
				missingRels = append(missingRels, t.localRel)
			}
		}
		if len(missingRels) > 0 {
			matched, idxErr := repo.IndexedEntriesMatch(ctx, missingRels)
			if idxErr != nil {
				return nil, fmt.Errorf("query Git index in %q: %w", rp.root.Name, idxErr)
			}
			for j := range rp.targets {
				t := &rp.targets[j]
				if !t.wholeRepo && t.leafKind == GitTargetKindMissing {
					if matched[t.localRel] {
						t.leafKind = GitTargetKindDeleted
						t.deletedInIndex = true
					} else {
						return nil, fmt.Errorf("git_stage path %q does not exist in %q (working tree or Git index)", t.localRel, rp.root.Name)
					}
				}
			}
		}

		dryPaths := make([]string, 0, len(rp.targets))
		for _, t := range rp.targets {
			if t.wholeRepo {
				dryPaths = append(dryPaths, ".")
			} else {
				dryPaths = append(dryPaths, t.localRel)
			}
		}
		if dryErr := repo.DryRunStage(ctx, dryPaths...); dryErr != nil {
			return nil, fmt.Errorf("git_stage pre-flight failed in %q: %w", rp.root.Name, dryErr)
		}
	}

	plan := &GitStagePlan{
		sealed:       true,
		owner:        e,
		planID:       newOpaqueStageID("gsp"),
		rootsVersion: rootsVer,
		rootsSnap:    rootsSnap,
		rootSelector: rootSelector,
		rawPaths:     slices.Clone(paths),
		repos:        repos,
		order:        order,
		createdAt:    time.Now(),
	}
	plan.fingerprint = computeGitStagePlanFingerprint(plan)
	// Post-planning consistency check so roots, HEAD, or target entries that
	// mutated while PrepareGitStage's DryRunStage ran never produce a stale plan.
	if err := plan.verifyWorkspaceRoots(); err != nil {
		return nil, err
	}
	for i := range plan.repos {
		if err := plan.verifyRepoFilesystemTargets(i); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func repoLiteralPaths(rp repoStagePlan) []string {
	files := make([]string, 0, len(rp.targets))
	for _, t := range rp.targets {
		if t.wholeRepo {
			files = append(files, ".")
		} else {
			files = append(files, t.localRel)
		}
	}
	return files
}

func (p *GitStagePlan) verifyWorkspaceRoots() error {
	curRoots, curVer := p.owner.workspaceRootsWithVersion()
	if curVer != p.rootsVersion {
		return fmt.Errorf("workspace roots changed since git_stage plan %s was created", p.planID)
	}
	if len(curRoots) != len(p.rootsSnap) {
		return fmt.Errorf("workspace roots count changed since git_stage plan %s was created", p.planID)
	}
	for i, snap := range p.rootsSnap {
		cur := curRoots[i]
		if cur.Name != snap.name || cur.Dir != snap.dir {
			return fmt.Errorf("workspace root %q changed since git_stage plan %s was created", snap.name, p.planID)
		}
		if snap.dirInfo != nil {
			curInfo, err := os.Stat(cur.Dir)
			if err != nil || !curInfo.IsDir() || !os.SameFile(snap.dirInfo, curInfo) {
				return fmt.Errorf("workspace root %q physical directory changed since git_stage plan %s was created", snap.name, p.planID)
			}
		}
		if snap.canonDir != "" {
			if c, ok := canonicalizePathWithAncestors(cur.Dir); !ok || c != snap.canonDir {
				return fmt.Errorf("workspace root %q canonical path changed since git_stage plan %s was created", snap.name, p.planID)
			}
		}
	}
	return nil
}

type stageFileStateSnap struct {
	path       string
	exists     bool
	isDir      bool
	isLink     bool
	info       os.FileInfo
	size       int64
	modTime    time.Time
	linkTarget string
	sum        [32]byte
	hasSum     bool
}

func captureStageFileStateSnap(p string) (stageFileStateSnap, error) {
	fi, err := fsident.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return stageFileStateSnap{path: p, exists: false}, nil
		}
		return stageFileStateSnap{}, fmt.Errorf("stat %q during git_stage pre-flight: %w", p, err)
	}
	snap := stageFileStateSnap{
		path:    p,
		exists:  true,
		info:    fi,
		size:    fi.Size(),
		modTime: fi.ModTime(),
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		snap.isLink = true
		target, rErr := os.Readlink(p)
		if rErr != nil {
			return stageFileStateSnap{}, fmt.Errorf("readlink %q during git_stage pre-flight: %w", p, rErr)
		}
		snap.linkTarget = target
		// Also capture resolved file contents when the link points to a small
		// regular file (e.g. symlinked .gitignore or global excludes file).
		if st, sErr := os.Stat(p); sErr == nil && !st.IsDir() && st.Mode().IsRegular() && st.Size() <= 1<<20 {
			if data, dErr := os.ReadFile(p); dErr == nil {
				snap.sum = sha256.Sum256(data)
				snap.hasSum = true
			}
		}
		return snap, nil
	}
	if fi.IsDir() {
		snap.isDir = true
		return snap, nil
	}
	if fi.Mode().IsRegular() && fi.Size() <= 1<<20 {
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return stageFileStateSnap{}, fmt.Errorf("read %q during git_stage pre-flight: %w", p, rErr)
		}
		snap.sum = sha256.Sum256(data)
		snap.hasSum = true
	}
	return snap, nil
}

func verifyStageFileStateSnap(before stageFileStateSnap) error {
	after, err := captureStageFileStateSnap(before.path)
	if err != nil {
		return err
	}
	if before.exists != after.exists || before.isDir != after.isDir || before.isLink != after.isLink {
		return fmt.Errorf("%q changed during git_stage pre-flight", before.path)
	}
	if !before.exists {
		return nil
	}
	if before.info != nil && after.info != nil && !os.SameFile(before.info, after.info) {
		return fmt.Errorf("%q physical identity changed during git_stage pre-flight", before.path)
	}
	if before.isLink && before.linkTarget != after.linkTarget {
		return fmt.Errorf("symlink %q target changed during git_stage pre-flight", before.path)
	}
	if !before.isDir {
		if before.size != after.size || !before.modTime.Equal(after.modTime) {
			return fmt.Errorf("%q modified during git_stage pre-flight", before.path)
		}
		if before.hasSum != after.hasSum || (before.hasSum && before.sum != after.sum) {
			return fmt.Errorf("%q content changed during git_stage pre-flight", before.path)
		}
	}
	return nil
}

func parseGitConfigExcludesFiles(cfgPath string) []string {
	fi, err := os.Stat(cfgPath)
	if err != nil || fi.IsDir() || fi.Size() > 1<<20 {
		return nil
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil
	}
	var out []string
	inCore := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sec := strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			inCore = sec == "core"
			continue
		}
		if !inCore {
			continue
		}
		key, val, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		if strings.ToLower(strings.TrimSpace(key)) != "excludesfile" {
			continue
		}
		if idx := strings.IndexAny(val, "#;"); idx >= 0 {
			val = val[:idx]
		}
		val = strings.TrimSpace(val)
		val = strings.Trim(val, "\"")
		if val == "" {
			continue
		}
		if strings.HasPrefix(val, "~/") {
			if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
				val = filepath.Join(home, val[2:])
			}
		} else if !filepath.IsAbs(val) {
			val = filepath.Join(filepath.Dir(cfgPath), val)
		}
		out = append(out, filepath.Clean(val))
	}
	return out
}

func collectRepoLocalIgnorePaths(rp repoStagePlan) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}

	add(filepath.Join(rp.canonDir, ".gitignore"))
	if gd := rp.execIdentity.GitDir(); gd != "" {
		add(filepath.Join(gd, "info", "exclude"))
		add(filepath.Join(gd, "config"))
		add(filepath.Join(gd, "config.worktree"))
	}
	if cd := rp.execIdentity.CommonDir(); cd != "" {
		add(filepath.Join(cd, "info", "exclude"))
		add(filepath.Join(cd, "config"))
	}

	// Ancestor .gitignore files for every planned target inside the work tree.
	for _, t := range rp.targets {
		if t.wholeRepo {
			continue
		}
		cur := t.parentDir
		if t.leafKind == GitTargetKindDir && t.leafAbs != "" {
			add(filepath.Join(t.leafAbs, ".gitignore"))
		}
		for cur != "" {
			if _, ok := pathWithinDir(rp.canonDir, cur); !ok {
				break
			}
			add(filepath.Join(cur, ".gitignore"))
			if cur == rp.canonDir {
				break
			}
			next := filepath.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	return out
}

func collectExternalExcludesPaths(rp repoStagePlan, localSeen map[string]bool) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if localSeen[clean] || seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}

	var cfgFiles []string
	if gd := rp.execIdentity.GitDir(); gd != "" {
		cfgFiles = append(cfgFiles, filepath.Join(gd, "config"), filepath.Join(gd, "config.worktree"))
	}
	if cd := rp.execIdentity.CommonDir(); cd != "" && cd != rp.execIdentity.GitDir() {
		cfgFiles = append(cfgFiles, filepath.Join(cd, "config"))
	}
	if globalCfg := os.Getenv("GIT_CONFIG_GLOBAL"); globalCfg != "" && globalCfg != os.DevNull {
		cfgFiles = append(cfgFiles, globalCfg)
	} else if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
		cfgFiles = append(cfgFiles, filepath.Join(home, ".gitconfig"))
	}
	for _, cfg := range cfgFiles {
		for _, ex := range parseGitConfigExcludesFiles(cfg) {
			add(ex)
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		add(filepath.Join(xdg, "git", "ignore"))
	} else if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
		add(filepath.Join(home, ".config", "git", "ignore"))
	}
	return out
}

func hashStageDirEntries(dir string) ([32]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return [32]byte{}, err
	}
	h := sha256.New()
	for _, ent := range entries {
		fmt.Fprintf(h, "%s\x00%d\x00", ent.Name(), uint32(ent.Type()))
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

type repoPreflightBaseline struct {
	ignoreSnaps      []stageFileStateSnap
	regularLeafInfos map[int]os.FileInfo
	dirEntryHashes   map[int][32]byte
	indexSnap        *stageFileStateSnap
}

func captureRepoPreflightBaseline(rp repoStagePlan) (repoPreflightBaseline, error) {
	localPaths := collectRepoLocalIgnorePaths(rp)
	localSeen := make(map[string]bool, len(localPaths))
	ignoreSnaps := make([]stageFileStateSnap, 0, len(localPaths)+2)
	for _, p := range localPaths {
		localSeen[p] = true
		snap, err := captureStageFileStateSnap(p)
		if err != nil {
			return repoPreflightBaseline{}, err
		}
		ignoreSnaps = append(ignoreSnaps, snap)
	}
	for _, p := range collectExternalExcludesPaths(rp, localSeen) {
		snap, err := captureStageFileStateSnap(p)
		if err != nil {
			// External excludes files outside the workspace (e.g. ~/.config/git/ignore)
			// may be inaccessible in sandboxed environments where git itself also
			// cannot read them; ignore permission errors while still tracking any
			// readable excludes file.
			if errors.Is(err, os.ErrPermission) {
				continue
			}
			return repoPreflightBaseline{}, err
		}
		ignoreSnaps = append(ignoreSnaps, snap)
	}

	var regularInfos map[int]os.FileInfo
	var dirHashes map[int][32]byte
	hasDeleted := false
	for j, t := range rp.targets {
		if t.wholeRepo {
			continue
		}
		switch t.leafKind {
		case GitTargetKindRegular:
			fi, err := fsident.Lstat(t.leafAbs)
			if err != nil {
				return repoPreflightBaseline{}, fmt.Errorf("stat target file %q in %q: %w", t.localRel, rp.root.Name, err)
			}
			if regularInfos == nil {
				regularInfos = make(map[int]os.FileInfo)
			}
			regularInfos[j] = fi
		case GitTargetKindDir:
			sum, err := hashStageDirEntries(t.leafAbs)
			if err != nil {
				return repoPreflightBaseline{}, fmt.Errorf("inspect target directory %q in %q: %w", t.localRel, rp.root.Name, err)
			}
			if dirHashes == nil {
				dirHashes = make(map[int][32]byte)
			}
			dirHashes[j] = sum
		case GitTargetKindDeleted:
			hasDeleted = true
		}
	}

	var idxSnap *stageFileStateSnap
	if hasDeleted && rp.execIdentity.GitDir() != "" {
		snap, err := captureStageFileStateSnap(filepath.Join(rp.execIdentity.GitDir(), "index"))
		if err != nil {
			return repoPreflightBaseline{}, err
		}
		idxSnap = &snap
	}
	return repoPreflightBaseline{
		ignoreSnaps:      ignoreSnaps,
		regularLeafInfos: regularInfos,
		dirEntryHashes:   dirHashes,
		indexSnap:        idxSnap,
	}, nil
}

func verifyRepoPreflightBaseline(planID string, rp repoStagePlan, base repoPreflightBaseline) error {
	for _, snap := range base.ignoreSnaps {
		if err := verifyStageFileStateSnap(snap); err != nil {
			return fmt.Errorf("git_stage pre-flight invalidated in %q for plan %s: ignore/config rule changed (target may now be ignored): %w", rp.root.Name, planID, err)
		}
	}
	for j, preInfo := range base.regularLeafInfos {
		t := rp.targets[j]
		curInfo, err := os.Lstat(t.leafAbs)
		if err != nil || curInfo.Mode()&os.ModeSymlink != 0 || curInfo.IsDir() || !curInfo.Mode().IsRegular() || !os.SameFile(preInfo, curInfo) {
			return fmt.Errorf("target file %q in %q changed during git_stage pre-flight for plan %s", t.localRel, rp.root.Name, planID)
		}
	}
	for j, preHash := range base.dirEntryHashes {
		t := rp.targets[j]
		curHash, err := hashStageDirEntries(t.leafAbs)
		if err != nil || curHash != preHash {
			return fmt.Errorf("target directory %q entries in %q changed during git_stage pre-flight for plan %s", t.localRel, rp.root.Name, planID)
		}
	}
	if base.indexSnap != nil {
		if err := verifyStageFileStateSnap(*base.indexSnap); err != nil {
			return fmt.Errorf("git index in %q changed during deleted-target pre-flight for plan %s: %w", rp.root.Name, planID, err)
		}
	}
	return nil
}

func (p *GitStagePlan) buildWatchTargetsForRepos(repoIndices []int) []gotools.DirWatchTarget {
	const maxLeafWatchCount = 64
	var targets []gotools.DirWatchTarget
	seenCritDir := make(map[string]bool)
	seenCritFile := make(map[string]bool)
	leafWatches := 0

	addDirWatch := func(dir string) {
		if dir == "" || seenCritDir[dir] {
			return
		}
		if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return
		}
		seenCritDir[dir] = true
		targets = append(targets, gotools.DirWatchTarget{
			CanonDir: dir,
			Role:     gotools.WatchRoleCritical,
		})
	}
	addFileWatch := func(filePath string) {
		if filePath == "" || seenCritFile[filePath] {
			return
		}
		if fi, err := os.Lstat(filePath); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() || !fi.Mode().IsRegular() {
			return
		}
		seenCritFile[filePath] = true
		targets = append(targets, gotools.DirWatchTarget{
			GitHeadPath: filePath,
			Role:        gotools.WatchRoleCritical,
		})
	}

	for _, idx := range repoIndices {
		if idx < 0 || idx >= len(p.repos) {
			continue
		}
		rp := p.repos[idx]
		for _, wt := range rp.execIdentity.WatchTargets() {
			if wt.Role == gitidentity.WatchRoleSharedReftable {
				targets = append(targets, gotools.DirWatchTarget{
					GitHeadPath:  wt.Path,
					Role:         gotools.WatchRoleSharedReftable,
					VerifyShared: rp.execIdentity.NewSharedReftableVerifier(),
				})
				continue
			}
			if wt.CanonDir != "" {
				seenCritDir[wt.CanonDir] = true
			}
			if wt.Path != "" {
				seenCritFile[wt.Path] = true
			}
			targets = append(targets, gotools.DirWatchTarget{
				RawDir:      wt.RawDir,
				CanonDir:    wt.CanonDir,
				GitHeadPath: wt.Path,
				Role:        gotools.WatchRoleCritical,
			})
		}

		// Watch existing repo-local ignore/config sources directly.
		for _, ign := range collectRepoLocalIgnorePaths(rp) {
			addFileWatch(ign)
		}

		// Watch parent directories, intermediate symlinks, and (up to a bounded
		// FD budget) regular/dir leaves. Never pass dangling symlinks or deleted
		// leaves directly to StartDirEventWatchMulti.
		for _, t := range rp.targets {
			for _, sym := range t.symlinks {
				// Ancestor symlinks outside the workspace root (e.g. macOS
				// /var -> private/var) are already covered by rp.execIdentity's
				// root watch chain and verified synchronously via Lstat/Readlink.
				if !sym.inRoot {
					continue
				}
				addDirWatch(filepath.Dir(sym.linkPath))
				if sym.linkPath != "" && !seenCritDir[sym.linkPath] {
					if fi, err := os.Stat(sym.linkPath); err == nil && fi.IsDir() {
						seenCritDir[sym.linkPath] = true
						targets = append(targets, gotools.DirWatchTarget{
							RawDir: sym.linkPath,
							Role:   gotools.WatchRoleCritical,
						})
					}
				}
			}
			if t.wholeRepo {
				continue
			}
			addDirWatch(t.parentDir)
			if leafWatches >= maxLeafWatchCount {
				continue
			}
			switch t.leafKind {
			case GitTargetKindRegular:
				if !seenCritFile[t.leafAbs] {
					addFileWatch(t.leafAbs)
					leafWatches++
				}
			case GitTargetKindDir:
				if !seenCritDir[t.leafAbs] {
					addDirWatch(t.leafAbs)
					leafWatches++
				}
			}
		}
	}
	return targets
}

func (p *GitStagePlan) verifyRepoFilesystemTargets(repoIdx int) error {
	if repoIdx < 0 || repoIdx >= len(p.repos) {
		return fmt.Errorf("invalid repository index %d for git_stage plan %s", repoIdx, p.planID)
	}
	rp := p.repos[repoIdx]
	if err := rp.execIdentity.Verify(); err != nil {
		return fmt.Errorf("repository %q HEAD/identity changed since git_stage plan %s was created (re-approval required): %w", rp.root.Name, p.planID, err)
	}
	for _, t := range rp.targets {
		for _, sym := range t.symlinks {
			curInfo, lErr := os.Lstat(sym.linkPath)
			if lErr != nil || curInfo.Mode()&os.ModeSymlink == 0 || !os.SameFile(sym.linkInfo, curInfo) {
				return fmt.Errorf("symlink %q changed since git_stage plan %s was created", sym.linkPath, p.planID)
			}
			curTarget, rErr := os.Readlink(sym.linkPath)
			if rErr != nil || curTarget != sym.rawTarget {
				return fmt.Errorf("symlink %q target changed (%q -> %q) since git_stage plan %s was created", sym.linkPath, sym.rawTarget, curTarget, p.planID)
			}
		}
		if t.wholeRepo {
			continue
		}
		if t.parentDir != "" && t.parentDirInfo != nil {
			curParent, pErr := os.Stat(t.parentDir)
			if pErr != nil || !curParent.IsDir() || !os.SameFile(t.parentDirInfo, curParent) {
				return fmt.Errorf("parent directory for %q in %q changed since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
			if c, ok := canonicalizePathWithAncestors(t.parentDir); !ok || c != t.parentDir {
				return fmt.Errorf("parent directory canonical path for %q in %q changed since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
		}
		curLeaf, lErr := os.Lstat(t.leafAbs)
		switch t.leafKind {
		case GitTargetKindRegular:
			if lErr != nil || curLeaf.Mode()&os.ModeSymlink != 0 || curLeaf.IsDir() || !curLeaf.Mode().IsRegular() {
				return fmt.Errorf("target file %q in %q changed or disappeared since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
		case GitTargetKindSymlink:
			if lErr != nil || curLeaf.Mode()&os.ModeSymlink == 0 || (t.leafInfo != nil && !os.SameFile(t.leafInfo, curLeaf)) {
				return fmt.Errorf("target symlink %q in %q changed since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
			curTarget, rErr := os.Readlink(t.leafAbs)
			if rErr != nil || curTarget != t.leafLinkTarget {
				return fmt.Errorf("target symlink %q in %q retargeted since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
		case GitTargetKindDir:
			if lErr != nil || curLeaf.Mode()&os.ModeSymlink != 0 || !curLeaf.IsDir() || (t.leafInfo != nil && !os.SameFile(t.leafInfo, curLeaf)) {
				return fmt.Errorf("target directory %q in %q changed since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
		case GitTargetKindDeleted:
			if !os.IsNotExist(lErr) {
				return fmt.Errorf("deleted target %q in %q reappeared on disk since git_stage plan %s was created", t.localRel, rp.root.Name, p.planID)
			}
		default:
			return fmt.Errorf("invalid target kind for %q in %q", t.localRel, rp.root.Name)
		}
	}
	return nil
}

// preflightRepoBlocking runs the blocking read-only Git validation for one
// repository batch (deleted index verification + `git add --dry-run`).
func (p *GitStagePlan) preflightRepoBlocking(ctx context.Context, repoIdx int) error {
	if repoIdx < 0 || repoIdx >= len(p.repos) {
		return fmt.Errorf("invalid repository index %d for git_stage plan %s", repoIdx, p.planID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rp := p.repos[repoIdx]
	var deletedRels []string
	for _, t := range rp.targets {
		if !t.wholeRepo && t.leafKind == GitTargetKindDeleted {
			deletedRels = append(deletedRels, t.localRel)
		}
	}
	repo := git.NewRepoAtDir(rp.canonDir)
	if len(deletedRels) > 0 {
		matched, idxErr := repo.IndexedEntriesMatch(ctx, deletedRels)
		if idxErr != nil {
			return fmt.Errorf("re-verify deleted Git index entries in %q: %w", rp.root.Name, idxErr)
		}
		for _, rel := range deletedRels {
			if !matched[rel] {
				return fmt.Errorf("deleted target %q is no longer in Git index of %q", rel, rp.root.Name)
			}
		}
	}
	dryPaths := repoLiteralPaths(rp)
	if dryErr := repo.DryRunStage(ctx, dryPaths...); dryErr != nil {
		return fmt.Errorf("git_stage pre-flight failed in %q for plan %s: %w", rp.root.Name, p.planID, dryErr)
	}
	return nil
}

// preflightAndFinalizeRepos implements the two-stage pre-launch verification
// across repoIndices:
//  1. Fail fast on caller/route policy, workspace roots, and physical targets.
//  2. Arm kernel directory/HEAD/ignore/target watches and capture pre-dry-run
//     baselines across ALL repoIndices BEFORE spawning any read-only Git process.
//  3. Run blocking PreflightRepo (`IndexedEntriesMatch` + `DryRunStage`) for
//     EVERY repo in repoIndices.
//  4. STRICTLY AFTER the last `DryRunStage` returns, drain all kernel watch
//     events (catching transient switch-and-restore drift), optionally arm a
//     fresh watch covering command construction through cmd.Start, re-verify
//     workspace roots, physical/Git identities, symlinks, parents, leaves,
//     pre-vs-post ignore/target baselines, AND re-run preExecVerify(ctx).
func (p *GitStagePlan) preflightAndFinalizeRepos(
	ctx context.Context,
	repoIndices []int,
	preExecVerify func(context.Context) error,
	keepFinalWatch bool,
) (*gotools.DirEventWatch, uint64, error) {
	if len(repoIndices) == 0 {
		return nil, 0, errors.New("git_stage pre-flight has no target repositories")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	// Step 1: Fail-fast pre-check before spawning read-only Git subprocesses.
	if preExecVerify != nil {
		if err := preExecVerify(ctx); err != nil {
			return nil, 0, err
		}
	}
	if err := p.verifyWorkspaceRoots(); err != nil {
		return nil, 0, err
	}
	for _, idx := range repoIndices {
		if err := p.verifyRepoFilesystemTargets(idx); err != nil {
			return nil, 0, err
		}
	}

	// Step 2: Arm kernel watch and capture ignore/target baselines BEFORE dry-run.
	watchTargets := p.buildWatchTargetsForRepos(repoIndices)
	var attemptWatch *gotools.DirEventWatch
	if len(watchTargets) > 0 {
		w, err := gotools.StartDirEventWatchMulti(watchTargets)
		if err != nil {
			return nil, 0, fmt.Errorf("arm git_stage pre-flight watch for plan %s: %w", p.planID, err)
		}
		attemptWatch = w
		defer func() {
			if attemptWatch != nil {
				attemptWatch.Close()
			}
		}()
	}

	baselines := make([]repoPreflightBaseline, len(repoIndices))
	for pos, idx := range repoIndices {
		b, err := captureRepoPreflightBaseline(p.repos[idx])
		if err != nil {
			return nil, 0, err
		}
		baselines[pos] = b
	}

	// Step 3: Blocking PreflightRepo across all required repositories.
	for _, idx := range repoIndices {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if attemptWatch != nil {
			if err := attemptWatch.Drifted(); err != nil {
				return nil, 0, fmt.Errorf("git_stage pre-flight detected concurrent drift for plan %s: %w", p.planID, err)
			}
		}
		if err := p.preflightRepoBlocking(ctx, idx); err != nil {
			return nil, 0, err
		}
	}

	// Step 4: Post-dry-run finalization strictly AFTER the last DryRunStage returns.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if attemptWatch != nil {
		if err := attemptWatch.DrainCheck(); err != nil {
			return nil, 0, fmt.Errorf("git_stage pre-flight detected concurrent drift for plan %s: %w", p.planID, err)
		}
		attemptWatch.Close()
		attemptWatch = nil
	}

	var finalWatch *gotools.DirEventWatch
	if keepFinalWatch {
		finalTargets := p.buildWatchTargetsForRepos(repoIndices)
		if len(finalTargets) > 0 {
			fw, err := gotools.StartDirEventWatchMulti(finalTargets)
			if err != nil {
				return nil, 0, fmt.Errorf("arm git_stage launch watch for plan %s: %w", p.planID, err)
			}
			finalWatch = fw
		}
	}
	closeFinalOnErr := func(err error) (*gotools.DirEventWatch, uint64, error) {
		if finalWatch != nil {
			finalWatch.Close()
		}
		return nil, 0, err
	}

	if err := p.verifyWorkspaceRoots(); err != nil {
		return closeFinalOnErr(err)
	}
	rootsVer := p.owner.WorkspaceRootsVersion()
	if rootsVer != p.rootsVersion {
		return closeFinalOnErr(fmt.Errorf("workspace roots changed since git_stage plan %s was created", p.planID))
	}
	for pos, idx := range repoIndices {
		if err := ctx.Err(); err != nil {
			return closeFinalOnErr(err)
		}
		if err := p.verifyRepoFilesystemTargets(idx); err != nil {
			return closeFinalOnErr(err)
		}
		if err := verifyRepoPreflightBaseline(p.planID, p.repos[idx], baselines[pos]); err != nil {
			return closeFinalOnErr(err)
		}
	}

	// Re-run live policy/route/owner/scope/TTL callback STRICTLY AFTER every
	// blocking DryRunStage subprocess has returned.
	if preExecVerify != nil {
		if err := preExecVerify(ctx); err != nil {
			return closeFinalOnErr(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return closeFinalOnErr(err)
	}
	if finalWatch != nil {
		if err := finalWatch.WaitPending(); err != nil {
			return closeFinalOnErr(fmt.Errorf("git_stage pre-flight detected concurrent drift for plan %s: %w", p.planID, err))
		}
		if err := finalWatch.Drifted(); err != nil {
			return closeFinalOnErr(fmt.Errorf("git_stage pre-flight detected concurrent drift for plan %s: %w", p.planID, err))
		}
	}
	return finalWatch, rootsVer, nil
}

// VerifyRepoTargets re-verifies workspace roots, repository GitExecutionIdentity,
// symlink chains, parent directories, leaf kinds (including deleted Git index
// entries), and read-only Git stageability (DryRunStage) with post-dry-run
// consistency verification for one repository batch without inspecting other
// already-completed repositories.
func (p *GitStagePlan) VerifyRepoTargets(ctx context.Context, repoIdx int) error {
	if p == nil || !p.sealed || p.owner == nil || len(p.repos) == 0 {
		return errors.New("invalid or unsealed git stage plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, _, err := p.preflightAndFinalizeRepos(ctx, []int{repoIdx}, nil, false)
	return err
}

// Verify re-verifies EVERY workspace root, repository GitExecutionIdentity,
// intermediate symlink chain, parent directory identity, target leaf kind
// (including Git index membership for deleted targets), and read-only Git
// stageability (DryRunStage) with post-dry-run consistency verification across
// ALL repositories in the plan against live state.
func (p *GitStagePlan) Verify(ctx context.Context) error {
	if p == nil || !p.sealed || p.owner == nil || len(p.repos) == 0 {
		return errors.New("invalid or unsealed git stage plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	all := make([]int, len(p.repos))
	for i := range p.repos {
		all[i] = i
	}
	_, _, err := p.preflightAndFinalizeRepos(ctx, all, nil, false)
	return err
}

// ResolveGitStageTargets validates and resolves every path in paths via
// PrepareGitStage BEFORE any Git index is mutated, returning the ordered list
// of validated targets.
func (e *Engine) ResolveGitStageTargets(ctx context.Context, rootSelector string, paths []string) ([]GitStageTarget, error) {
	plan, err := e.PrepareGitStage(ctx, rootSelector, paths)
	if err != nil {
		return nil, err
	}
	return plan.Targets(), nil
}

// --- Pre-Execution Verification Context Hook & Per-Repo Canonical Locks ---

type gitStagePreExecVerifyKey struct{}
type gitStageFinalizeCheckKey struct{}

// WithGitStagePreExecVerify attaches an optional live verification callback to
// ctx invoked by Engine.ExecuteGitStagePlan before blocking preflight AND
// strictly after all blocking DryRunStage calls return on EVERY repository
// batch and EVERY index.lock retry attempt.
// If ctx already carries a pre-exec verifier, the new callback is chained after
// the existing one so layered guards (caller policy, router epoch, IPC attach
// epoch, handle TTL) are all enforced on every attempt.
func WithGitStagePreExecVerify(ctx context.Context, fn func(context.Context) error) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	if prev := gitStagePreExecVerifyFromContext(ctx); prev != nil {
		chained := func(vctx context.Context) error {
			if err := prev(vctx); err != nil {
				return err
			}
			return fn(vctx)
		}
		return context.WithValue(ctx, gitStagePreExecVerifyKey{}, chained)
	}
	return context.WithValue(ctx, gitStagePreExecVerifyKey{}, fn)
}

func gitStagePreExecVerifyFromContext(ctx context.Context) func(context.Context) error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(gitStagePreExecVerifyKey{}).(func(context.Context) error)
	return fn
}

// WithGitStageFinalizeCheck attaches an optional strictly non-blocking,
// in-memory verification callback to ctx invoked immediately before
// `cmd.Start()` on every Git staging attempt. Callbacks MUST NOT spawn
// subprocesses, perform disk I/O, or wait on potentially blocking locks.
func WithGitStageFinalizeCheck(ctx context.Context, fn func() error) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	if prev := gitStageFinalizeCheckFromContext(ctx); prev != nil {
		chained := func() error {
			if err := prev(); err != nil {
				return err
			}
			return fn()
		}
		return context.WithValue(ctx, gitStageFinalizeCheckKey{}, chained)
	}
	return context.WithValue(ctx, gitStageFinalizeCheckKey{}, fn)
}

func gitStageFinalizeCheckFromContext(ctx context.Context) func() error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(gitStageFinalizeCheckKey{}).(func() error)
	return fn
}

// HasGitStagePreExecGuard reports whether ctx carries any local pre-exec or
// non-blocking finalize verification hooks.
func HasGitStagePreExecGuard(ctx context.Context) bool {
	return gitStagePreExecVerifyFromContext(ctx) != nil || gitStageFinalizeCheckFromContext(ctx) != nil
}

// VerifyGitStagePreExec runs any chained pre-exec and finalize guards on ctx.
func VerifyGitStagePreExec(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn := gitStagePreExecVerifyFromContext(ctx); fn != nil {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	if fin := gitStageFinalizeCheckFromContext(ctx); fin != nil {
		if err := fin(); err != nil {
			return err
		}
	}
	return nil
}

// VerifyGitStageFinalize runs any chained non-blocking finalize guards on ctx.
func VerifyGitStageFinalize(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fin := gitStageFinalizeCheckFromContext(ctx); fin != nil {
		return fin()
	}
	return nil
}

var (
	stageRepoLocksMu sync.Mutex
	stageRepoLocks   = make(map[string]chan struct{})
)

func acquireCanonicalStageLocks(ctx context.Context, canonDirs []string) (func(), error) {
	if len(canonDirs) == 0 {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sorted := slices.Clone(canonDirs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	locks := make([]chan struct{}, 0, len(sorted))
	stageRepoLocksMu.Lock()
	for _, dir := range sorted {
		ch, ok := stageRepoLocks[dir]
		if !ok {
			ch = make(chan struct{}, 1)
			stageRepoLocks[dir] = ch
		}
		locks = append(locks, ch)
	}
	stageRepoLocksMu.Unlock()

	acquired := make([]chan struct{}, 0, len(locks))
	releaseAcquired := func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			<-acquired[i]
		}
	}
	for _, ch := range locks {
		if err := ctx.Err(); err != nil {
			releaseAcquired()
			return nil, err
		}
		select {
		case ch <- struct{}{}:
			acquired = append(acquired, ch)
		case <-ctx.Done():
			releaseAcquired()
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		releaseAcquired()
		return nil, err
	}
	return releaseAcquired, nil
}

// StageRepoOutcome classifies the execution status of one repository batch
// inside a StageExecution.
type StageRepoOutcome uint8

const (
	StageRepoNotStarted StageRepoOutcome = iota
	StageRepoCompleted
	StageRepoFailed
	StageRepoAborted
	StageRepoUncertain
)

func (o StageRepoOutcome) String() string {
	switch o {
	case StageRepoCompleted:
		return "completed"
	case StageRepoFailed:
		return "failed"
	case StageRepoAborted:
		return "aborted"
	case StageRepoUncertain:
		return "uncertain"
	default:
		return "not_started"
	}
}

// StageAttempt represents one concrete verification and staging attempt for a
// single repository batch within a StageExecution.
type StageAttempt struct {
	PlanID    string
	RepoIndex int
	RepoName  string
	CanonDir  string
	Attempt   int
	verifyFn  func(context.Context) error
}

// Verify runs the attempt's live verification checks before spawning `git add`.
func (a StageAttempt) Verify(ctx context.Context) error {
	if a.verifyFn == nil {
		return nil
	}
	return a.verifyFn(ctx)
}

// StageAttemptRecord captures the audit trail of one concrete staging attempt.
type StageAttemptRecord struct {
	AttemptSeq   uint64
	RepoIndex    int
	RepoName     string
	RepoAttempt  int
	RequiredAll  bool
	Started      bool
	Succeeded    bool
	Uncertain    bool
	Phase        git.StagePhase
	RejectReason string
}

type stageAttemptProof struct {
	attemptSeq   uint64
	repoIdx      int
	requiredAll  bool
	rootsVersion uint64
	watch        *gotools.DirEventWatch
	ready        bool
}

// StageExecution manages the lifecycle of executing an immutable GitStagePlan
// across one or more repositories, tracking per-repo outcomes, committed
// progress (firstMutationCommitted), live caller/route verification hooks,
// non-blocking finalize checks, and cancellation.
type StageExecution struct {
	planID                 string
	callerKey              string
	plan                   *GitStagePlan
	preExecVerify          func(context.Context) error
	finalizeCheck          func() error
	outcomes               []StageRepoOutcome
	completed              []bool
	completedNames         []string
	firstMutationCommitted bool
	attemptSeq             uint64
	attempts               []StageAttemptRecord
}

func newStageExecution(ctx context.Context, plan *GitStagePlan) *StageExecution {
	return &StageExecution{
		planID:        plan.PlanID(),
		callerKey:     gitStageCallerKey(ctx),
		plan:          plan,
		preExecVerify: gitStagePreExecVerifyFromContext(ctx),
		finalizeCheck: gitStageFinalizeCheckFromContext(ctx),
		outcomes:      make([]StageRepoOutcome, len(plan.repos)),
		completed:     make([]bool, len(plan.repos)),
	}
}

func (se *StageExecution) requiredRepoIndices(currentRepoIdx int) []int {
	if !se.firstMutationCommitted {
		all := make([]int, len(se.plan.repos))
		for i := range se.plan.repos {
			all[i] = i
		}
		return all
	}
	return []int{currentRepoIdx}
}

func (se *StageExecution) formatRepoError(repoIdx int, outcome StageRepoOutcome, verb string, err error) error {
	curName := se.plan.repos[repoIdx].root.Name
	if len(se.completedNames) == 0 {
		if outcome != StageRepoUncertain {
			return err
		}
		unexecuted := make([]string, 0, len(se.plan.repos)-repoIdx-1)
		for _, rem := range se.plan.repos[repoIdx+1:] {
			unexecuted = append(unexecuted, rem.root.Name)
		}
		if len(unexecuted) > 0 {
			return fmt.Errorf("git_stage %s %s (uncertain: %s; not executed: %s): %w",
				verb, curName, curName, strings.Join(unexecuted, ", "), err)
		}
		return fmt.Errorf("git_stage %s %s (uncertain: %s): %w", verb, curName, curName, err)
	}

	if outcome == StageRepoAborted || outcome == StageRepoNotStarted {
		remaining := make([]string, 0, len(se.plan.repos)-repoIdx)
		for _, rem := range se.plan.repos[repoIdx:] {
			remaining = append(remaining, rem.root.Name)
		}
		return fmt.Errorf("git_stage %s %s (already staged: %s; not executed: %s): %w",
			verb, curName, strings.Join(se.completedNames, ", "), strings.Join(remaining, ", "), err)
	}

	statusLabel := "failed"
	if outcome == StageRepoUncertain {
		statusLabel = "uncertain"
	}
	unexecuted := make([]string, 0, len(se.plan.repos)-repoIdx-1)
	for _, rem := range se.plan.repos[repoIdx+1:] {
		unexecuted = append(unexecuted, rem.root.Name)
	}
	if len(unexecuted) > 0 {
		return fmt.Errorf("git_stage %s %s (already staged: %s; %s: %s; not executed: %s): %w",
			verb, curName, strings.Join(se.completedNames, ", "), statusLabel, curName, strings.Join(unexecuted, ", "), err)
	}
	return fmt.Errorf("git_stage %s %s (already staged: %s; %s: %s): %w",
		verb, curName, strings.Join(se.completedNames, ", "), statusLabel, curName, err)
}

func (se *StageExecution) run(ctx context.Context) (mutated bool, err error) {
	unlock, lockErr := acquireCanonicalStageLocks(ctx, se.plan.CanonicalRepoDirs())
	if lockErr != nil {
		return false, lockErr
	}
	defer unlock()

	// Execute each repository sequentially through StageWithSplitGuards:
	//  - While firstMutationCommitted == false (attempt 0 AND EVERY index.lock
	//    retry of repo 0 before any real write has succeeded), preflight
	//    verifies ALL repositories in the plan (PreflightRepo + post-dry-run
	//    finalizePreflight + preExecVerify).
	//  - Once firstMutationCommitted == true, preflight verifies ONLY current
	//    repo i (never re-checking or resetting already-completed repos).
	//  - Right before cmd.Start(), finalizeAttempt performs strictly in-memory,
	//    non-blocking checks (cancel, latched watch drift/pending, rootsVersion,
	//    and non-blocking finalize guards).
	for i, rp := range se.plan.repos {
		if err := ctx.Err(); err != nil {
			se.outcomes[i] = StageRepoAborted
			return se.firstMutationCommitted, se.formatRepoError(i, StageRepoAborted, "canceled before", err)
		}

		files := repoLiteralPaths(rp)
		repo := git.NewRepoAtDir(rp.canonDir)

		var (
			curWatch *gotools.DirEventWatch
			proof    *stageAttemptProof
			recIdx   = -1
		)
		closeWatch := func() {
			if curWatch != nil {
				curWatch.Close()
				curWatch = nil
			}
			if proof != nil {
				proof.watch = nil
			}
		}

		preflight := func(actx context.Context, attemptNum int) error {
			// If a previous attempt on this repo passed preflight+finalize and
			// retried, it ran cmd.Start and failed cleanly on disk index.lock.
			if attemptNum > 0 && recIdx >= 0 && recIdx < len(se.attempts) && se.attempts[recIdx].RejectReason == "" {
				se.attempts[recIdx].Started = true
				se.attempts[recIdx].Phase = git.StagePhaseIndexLock
			}
			closeWatch()
			proof = nil

			se.attemptSeq++
			required := se.requiredRepoIndices(i)
			reqAll := !se.firstMutationCommitted
			se.attempts = append(se.attempts, StageAttemptRecord{
				AttemptSeq:  se.attemptSeq,
				RepoIndex:   i,
				RepoName:    rp.root.Name,
				RepoAttempt: attemptNum,
				RequiredAll: reqAll,
			})
			recIdx = len(se.attempts) - 1

			attempt := StageAttempt{
				PlanID:    se.planID,
				RepoIndex: i,
				RepoName:  rp.root.Name,
				CanonDir:  rp.canonDir,
				Attempt:   attemptNum,
				verifyFn: func(vctx context.Context) error {
					fw, rootsVer, vErr := se.plan.preflightAndFinalizeRepos(vctx, required, se.preExecVerify, true)
					if vErr != nil {
						return vErr
					}
					curWatch = fw
					proof = &stageAttemptProof{
						attemptSeq:   se.attemptSeq,
						repoIdx:      i,
						requiredAll:  reqAll,
						rootsVersion: rootsVer,
						watch:        fw,
						ready:        true,
					}
					return nil
				},
			}
			if vErr := attempt.Verify(actx); vErr != nil {
				se.attempts[recIdx].Phase = git.StagePhasePreflight
				se.attempts[recIdx].RejectReason = vErr.Error()
				return vErr
			}
			return nil
		}

		finalize := func() error {
			var finErr error
			switch {
			case ctx.Err() != nil:
				finErr = ctx.Err()
			case proof == nil || !proof.ready || proof.repoIdx != i:
				finErr = fmt.Errorf("git_stage launch rejected for %q: missing completed preflight proof", rp.root.Name)
			case proof.watch != nil && proof.watch.Drifted() != nil:
				finErr = fmt.Errorf("git_stage launch rejected for %q: %w", rp.root.Name, proof.watch.Drifted())
			case proof.watch != nil && proof.watch.VerifyPending():
				finErr = fmt.Errorf("git_stage launch rejected for %q: %w: watch verification still pending", rp.root.Name, gotools.ErrDirIdentityDrifted)
			case se.plan.owner.WorkspaceRootsVersion() != proof.rootsVersion:
				finErr = fmt.Errorf("workspace roots changed before git_stage launch for plan %s", se.planID)
			case se.finalizeCheck != nil:
				finErr = se.finalizeCheck()
			}
			if finErr != nil && recIdx >= 0 && recIdx < len(se.attempts) {
				se.attempts[recIdx].Phase = git.StagePhaseFinalize
				se.attempts[recIdx].RejectReason = finErr.Error()
			}
			return finErr
		}

		stageErr := repo.StageWithSplitGuards(ctx, files, preflight, finalize)
		closeWatch()

		if stageErr == nil {
			if recIdx >= 0 && recIdx < len(se.attempts) {
				se.attempts[recIdx].Started = true
				se.attempts[recIdx].Succeeded = true
			}
			se.outcomes[i] = StageRepoCompleted
			se.completed[i] = true
			se.completedNames = append(se.completedNames, rp.root.Name)
			se.firstMutationCommitted = true
			continue
		}

		phase := git.StagePhaseCommandFailed
		var stErr *git.StageError
		if errors.As(stageErr, &stErr) {
			phase = stErr.Phase
		}
		if recIdx >= 0 && recIdx < len(se.attempts) {
			se.attempts[recIdx].Phase = phase
			se.attempts[recIdx].Started = phase.Started()
			se.attempts[recIdx].Uncertain = phase.Uncertain()
			if se.attempts[recIdx].RejectReason == "" {
				se.attempts[recIdx].RejectReason = stageErr.Error()
			}
		}

		switch phase {
		case git.StagePhaseLockWait:
			se.outcomes[i] = StageRepoAborted
			verb := "aborted before"
			if ctx.Err() != nil {
				verb = "canceled before"
			}
			return se.firstMutationCommitted, se.formatRepoError(i, StageRepoAborted, verb, stageErr)
		case git.StagePhasePreflight, git.StagePhaseFinalize, git.StagePhaseStartFailed:
			se.outcomes[i] = StageRepoAborted
			return se.firstMutationCommitted, se.formatRepoError(i, StageRepoAborted, "aborted before", stageErr)
		case git.StagePhaseIndexLock:
			se.outcomes[i] = StageRepoFailed
			return se.firstMutationCommitted, se.formatRepoError(i, StageRepoFailed, "failed in", stageErr)
		case git.StagePhaseCanceledAfterStart:
			se.outcomes[i] = StageRepoUncertain
			return true, se.formatRepoError(i, StageRepoUncertain, "canceled during", stageErr)
		default:
			se.outcomes[i] = StageRepoFailed
			return true, se.formatRepoError(i, StageRepoFailed, "failed in", stageErr)
		}
	}
	return se.firstMutationCommitted, nil
}

// ExecuteGitStagePlan executes an immutable, sealed GitStagePlan created by
// this Engine. It acquires per-repo locks in canonical sorted physical-root
// order, re-verifies ALL repositories (including read-only DryRunStage) and
// live caller/route/policy hooks BEFORE the first write, and re-verifies each
// repository and live hook on EVERY repo batch and EVERY index.lock retry
// attempt under the repo index lock before spawning `git add`.
func (e *Engine) ExecuteGitStagePlan(ctx context.Context, plan *GitStagePlan) error {
	if e == nil {
		return errors.New("workspace engine is not available")
	}
	if plan == nil || !plan.sealed || plan.owner != e {
		return errors.New("invalid, unsealed, or foreign git_stage plan")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	exec := newStageExecution(ctx, plan)
	mutated, err := exec.run(ctx)
	if mutated {
		e.notifyChange()
	}
	return err
}

// --- Server-Owned, Caller-Bound, Time-Limited, One-Shot Stage Plan Handles ---

const gitStagePlanHandleTTL = 15 * time.Minute

type issuedStagePlan struct {
	plan      *GitStagePlan
	callerKey string
	expiresAt time.Time
	consumed  bool
}

type engineStagePlanStore struct {
	mu      sync.Mutex
	handles map[string]*issuedStagePlan
}

var (
	stagePlanStoresMu sync.Mutex
	stagePlanStores   = make(map[weak.Pointer[Engine]]*engineStagePlanStore)
)

func stagePlanStoreFor(e *Engine) *engineStagePlanStore {
	wp := weak.Make(e)
	stagePlanStoresMu.Lock()
	defer stagePlanStoresMu.Unlock()
	st, ok := stagePlanStores[wp]
	if !ok {
		st = &engineStagePlanStore{handles: make(map[string]*issuedStagePlan)}
		stagePlanStores[wp] = st
		runtime.AddCleanup(e, func(k weak.Pointer[Engine]) {
			stagePlanStoresMu.Lock()
			delete(stagePlanStores, k)
			stagePlanStoresMu.Unlock()
		}, wp)
	}
	return st
}

type gitStageCallerKeyCtxKey struct{}

// WithGitStageCallerKey binds an optional caller identity token onto ctx so
// server-issued GitStagePlanHandles can only be verified or executed by the
// same caller/session.
func WithGitStageCallerKey(ctx context.Context, key string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, gitStageCallerKeyCtxKey{}, key)
}

// GitStageCallerKey returns the explicit caller identity token bound onto ctx
// via WithGitStageCallerKey, or "" if none was set.
func GitStageCallerKey(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	k, _ := ctx.Value(gitStageCallerKeyCtxKey{}).(string)
	return k
}

func gitStageCallerKey(ctx context.Context) string {
	var parts []string
	if rs := ReviewSource(ctx); rs != "" {
		parts = append(parts, "rs:"+rs)
	}
	if ctx != nil {
		if k, ok := ctx.Value(gitStageCallerKeyCtxKey{}).(string); ok && k != "" {
			parts = append(parts, "ck:"+k)
		}
	}
	return strings.Join(parts, "|")
}

func (s *engineStagePlanStore) pruneLocked(now time.Time) {
	for id, entry := range s.handles {
		if entry == nil || entry.consumed || now.After(entry.expiresAt) {
			delete(s.handles, id)
		}
	}
}

// PrepareGitStageHandle prepares an immutable GitStagePlan on this Engine,
// retains it server-side under an opaque, caller-bound, time-limited, one-shot
// handle, and returns only the read-only handle summary to the caller.
func (e *Engine) PrepareGitStageHandle(ctx context.Context, paths []string, root string) (*GitStagePlanHandle, error) {
	plan, err := e.PrepareGitStage(ctx, root, paths)
	if err != nil {
		return nil, err
	}
	handleID := newOpaqueStageID("gsph")
	now := time.Now()
	expiresAt := now.Add(gitStagePlanHandleTTL)
	caller := gitStageCallerKey(ctx)

	st := stagePlanStoreFor(e)
	st.mu.Lock()
	st.pruneLocked(now)
	st.handles[handleID] = &issuedStagePlan{
		plan:      plan,
		callerKey: caller,
		expiresAt: expiresAt,
	}
	st.mu.Unlock()

	return &GitStagePlanHandle{
		HandleID:    handleID,
		PlanID:      plan.PlanID(),
		Fingerprint: plan.Fingerprint(),
		Summary:     plan.ApprovalSummary(),
		WritePaths:  plan.ResolvedWritePaths(),
		Repos:       plan.Repos(),
		ExpiresAt:   expiresAt,
	}, nil
}

// VerifyGitStageHandle validates that handleID exists on this Engine, is
// unconsumed and unexpired, matches the caller identity, and that its bound
// immutable GitStagePlan still verifies against live filesystem/Git state.
func (e *Engine) VerifyGitStageHandle(ctx context.Context, handleID string) error {
	if e == nil {
		return errors.New("workspace engine is not available")
	}
	if strings.TrimSpace(handleID) == "" {
		return errors.New("empty git_stage plan handle")
	}
	caller := gitStageCallerKey(ctx)
	now := time.Now()
	st := stagePlanStoreFor(e)
	st.mu.Lock()
	entry := st.handles[handleID]
	if entry == nil || entry.consumed || now.After(entry.expiresAt) || entry.callerKey != caller {
		if entry != nil && (entry.consumed || now.After(entry.expiresAt)) {
			delete(st.handles, handleID)
		}
		st.mu.Unlock()
		return fmt.Errorf("git_stage plan handle %q is invalid, expired, or unauthorized", handleID)
	}
	plan := entry.plan
	expiresAt := entry.expiresAt
	st.mu.Unlock()
	if err := plan.Verify(ctx); err != nil {
		return err
	}
	if time.Now().After(expiresAt) {
		return fmt.Errorf("git_stage plan handle %q expired during verification", handleID)
	}
	return nil
}

// ExecuteGitStageHandle atomically consumes handleID (one-shot, verifying
// caller identity and TTL) and executes its server-owned immutable GitStagePlan.
func (e *Engine) ExecuteGitStageHandle(ctx context.Context, handleID string) error {
	if e == nil {
		return errors.New("workspace engine is not available")
	}
	if strings.TrimSpace(handleID) == "" {
		return errors.New("empty git_stage plan handle")
	}
	caller := gitStageCallerKey(ctx)
	now := time.Now()
	st := stagePlanStoreFor(e)
	st.mu.Lock()
	st.pruneLocked(now)
	entry := st.handles[handleID]
	if entry == nil || entry.consumed || now.After(entry.expiresAt) || entry.callerKey != caller {
		st.mu.Unlock()
		return fmt.Errorf("git_stage plan handle %q is invalid, expired, consumed, or unauthorized", handleID)
	}
	entry.consumed = true
	plan := entry.plan
	expiresAt := entry.expiresAt
	ownerCaller := entry.callerKey
	delete(st.handles, handleID)
	st.mu.Unlock()
	execCtx := WithGitStagePreExecVerify(ctx, func(vctx context.Context) error {
		if err := vctx.Err(); err != nil {
			return err
		}
		if gitStageCallerKey(vctx) != ownerCaller {
			return fmt.Errorf("git_stage plan handle %q caller identity mismatch", handleID)
		}
		if time.Now().After(expiresAt) {
			return fmt.Errorf("git_stage plan handle %q expired during execution", handleID)
		}
		return nil
	})
	execCtx = WithGitStageFinalizeCheck(execCtx, func() error {
		if time.Now().After(expiresAt) {
			return fmt.Errorf("git_stage plan handle %q expired before launch", handleID)
		}
		return nil
	})
	return e.ExecuteGitStagePlan(execCtx, plan)
}
