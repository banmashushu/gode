package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"gode/internal/engine"
	"gode/internal/fsident"
	"gode/internal/git"
)

// CommandGrant is an in-memory local decision, never a provider permission
// update. Exact grants include the original command. Git grants deliberately
// match an operation on an exact set of paths, not an executable prefix.
type CommandGrant struct {
	argv                                     bool
	ID, Provider, Tool, Project              string
	Directory, TargetDir, Repository, Branch string
	Kind, Command                            string
	Files                                    []string
	backend, root, gitDir, scope             string
	launchIdentity                           os.FileInfo // physical launch directory identity
	dirIdentity                              os.FileInfo // physical target directory identity
	rootIdentity                             os.FileInfo // physical workspace root directory identity
	gitIdentity                              os.FileInfo // a newly cloned repository can reuse the path and branch
}

const (
	GrantExact     = "exact"
	GrantGitAdd    = "git add"
	GrantGitCommit = "git commit"
)

func (g CommandGrant) IsGitWrite() bool { return g.Kind == GrantGitAdd || g.Kind == GrantGitCommit }

func sameCommandFileInfo(a, b os.FileInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b)
}

func (g CommandGrant) clone() CommandGrant { g.Files = slices.Clone(g.Files); return g }
func (g CommandGrant) same(other CommandGrant) bool {
	return g.argv == other.argv && g.backend == other.backend && g.Provider == other.Provider && g.Tool == other.Tool &&
		g.root == other.root && g.scope == other.scope && g.Project == other.Project &&
		g.Directory == other.Directory && g.TargetDir == other.TargetDir &&
		sameCommandFileInfo(g.launchIdentity, other.launchIdentity) &&
		sameCommandFileInfo(g.dirIdentity, other.dirIdentity) &&
		sameCommandFileInfo(g.rootIdentity, other.rootIdentity) &&
		g.Repository == other.Repository && g.gitDir == other.gitDir && g.Branch == other.Branch &&
		(g.gitDir == "" || sameCommandFileInfo(g.gitIdentity, other.gitIdentity)) &&
		g.Kind == other.Kind && g.Command == other.Command && slices.Equal(g.Files, other.Files)
}

// Only parse a single literal invocation. Refuse expansions, redirections,
// shell control operators, concatenated words and any uncertain quoting.
// Nothing in this parser is executed.
func commandWords(text string) ([]string, bool) {
	if text == "" || len(text) > 32768 || strings.IndexFunc(text, unicode.IsControl) >= 0 {
		return nil, false
	}
	var words []string
	for text = strings.TrimLeft(text, " "); text != ""; text = strings.TrimLeft(text, " ") {
		var word string
		if q := text[0]; q == '\'' || q == '"' {
			var ok bool
			word, text, ok = strings.Cut(text[1:], string(q))
			if !ok || text != "" && text[0] != ' ' || strings.ContainsAny(word, "$\x60!%|;&<>^") {
				return nil, false
			}
			if strings.Contains(word, `\`) && !(filepath.Separator == '\\' && literalWindowsDriveDir.MatchString(word)) {
				return nil, false
			}
		} else {
			word, text, _ = strings.Cut(text, " ")
			if strings.ContainsAny(word, "|&;<>()'\"\\$\x60!#*?[]{}%^") {
				return nil, false
			}
		}
		if word == "" || strings.HasPrefix(word, "~") || len(words) >= 256 {
			return nil, false
		}
		words = append(words, word)
	}
	return words, len(words) > 0
}

// An explicit git -C overrides the process cwd. Reject ambiguous targets
// rather than reporting the launch directory as the repository.
func gitCommandDir(dir, cmd string) (string, bool) {
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "git" || !strings.HasPrefix(fields[1], "-C") {
		return "", false
	}
	words, _ := commandWords(cmd)
	return gitCwd(dir, words), true
}

func gitCwd(dir string, words []string) string {
	if len(words) < 4 || words[0] != "git" || words[1] != "-C" || strings.HasPrefix(words[3], "-") {
		return ""
	}
	target := words[2]
	if target == "" || strings.ContainsAny(target, "\x00\r\n") || slices.Contains(strings.Split(filepath.ToSlash(target), "/"), "..") {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.Clean(target)
}

func grantInput(input string, cmd *CommandContext) bool {
	// Inspect the original fields, including duplicates. Don't silently
	// ignore a provider's shell override, extra argv, environment or stdin.
	dec := json.NewDecoder(strings.NewReader(input))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	commands, dirs := 0, 0
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok || seen[key] {
			return false
		}
		seen[key] = true
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return false
		}
		switch {
		case slices.Contains(commandInputKeys, key):
			if len(cmd.args) > 0 {
				if string(v) != cmd.Text {
					return false
				}
			} else {
				var s string
				if json.Unmarshal(v, &s) != nil || s != cmd.Text {
					return false
				}
			}
			commands++
		case slices.Contains(commandDirectoryKeys, key):
			var s string
			if json.Unmarshal(v, &s) != nil || s == "" || slices.Contains(strings.Split(filepath.ToSlash(s), "/"), "..") {
				return false
			}
			dirs++
		case key == "description" || key == "timeout" || key == "timeout_ms":
		case key == "run_in_background" && string(v) == "false":
		default:
			return false
		}
	}
	return commands == 1 && dirs <= 1
}

func localTo(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// A pathspec can name a directory, glob, symlink or several files. Grants
// are only possible for regular files whose exact repository names are known.
func literalGitFiles(root, dir string, paths []string) []string {
	if len(paths) == 0 || len(paths) > 128 {
		return nil
	}
	files := make([]string, 0, len(paths))
	for _, name := range paths {
		if strings.TrimSpace(name) != name || name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "\\:*?[]") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil
		}
		for _, part := range strings.Split(name, "/") {
			if part == ".." || strings.EqualFold(part, ".git") {
				return nil
			}
		}
		abs := filepath.FromSlash(name)
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(dir, abs)
		}
		if !localTo(root, abs) {
			return nil
		}
		f, err := os.Lstat(abs)
		if err != nil || !f.Mode().IsRegular() {
			return nil
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil || filepath.Clean(real) != filepath.Clean(abs) {
			return nil
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return nil
		}
		for parent := filepath.Dir(abs); parent != root; parent = filepath.Dir(parent) {
			if parent == filepath.Dir(parent) {
				return nil
			}
			if _, err := os.Lstat(filepath.Join(parent, ".git")); !os.IsNotExist(err) {
				return nil
			}
		}
		files = append(files, filepath.ToSlash(rel))
	}
	slices.Sort(files)
	if len(slices.Compact(slices.Clone(files))) != len(files) {
		return nil
	}
	return files
}

func plainCommit(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for len(args) > 0 {
		if len(args) < 2 || (args[0] != "-m" && args[0] != "--message") || strings.TrimSpace(args[1]) == "" {
			return false
		}
		args = args[2:]
	}
	return true
}

var goPackageArg = regexp.MustCompile(`^(?:\./)?[a-zA-Z0-9_.-]+(?:/[a-zA-Z0-9_.-]+)*$`)
var goTestOption = regexp.MustCompile(`^-(?:count=[0-9]+|timeout=[0-9]+[smh]|run=[a-zA-Z0-9_./-]+)$`)

// Keep automatic reuse deliberately limited. An unknown executable or
// option stays eligible for a one-time manual decision only.
func exactCommand(words []string) bool {
	switch strings.Join(words, " ") {
	case "pwd", "ls", "ls -la", "ls -l", "git status", "git status --short", "git status -s", "git branch --show-current", "git diff", "git diff --cached", "git diff --stat", "git diff --cached --stat",
		"npm test", "npm run build", "npm run test", "pnpm test", "pnpm build", "pnpm run build", "yarn test", "yarn build", "cargo test", "cargo build", "make test", "make build":
		// Check boundaries too. A single quoted executable is not two words.
		return !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(w, " ") })
	}
	if len(words) < 2 || words[0] != "go" || !slices.Contains([]string{"test", "build", "vet"}, words[1]) {
		return false
	}
	for i := 2; i < len(words); i++ {
		arg := words[i]
		if arg == "-v" || arg == "-race" {
			continue
		}
		if words[1] == "test" && (goTestOption.MatchString(arg) || arg == "-short" || arg == "-cover") {
			continue
		}
		if words[1] == "test" && arg == "-run" && i+1 < len(words) && goTestOption.MatchString("-run="+words[i+1]) {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") || !goPackageArg.MatchString(arg) || slices.Contains(strings.Split(arg, "/"), "..") {
			return false
		}
	}
	return true
}

func hasGitMarker(dir string) bool {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return true
		}
		parent := filepath.Dir(dir)
		if dir == parent {
			return false
		}
		dir = parent
	}
}

func verifiedCommandGrant(ctx context.Context, p PendingApproval) *CommandGrant {
	c := p.Command
	if !p.canRemember || p.Provider == "" || p.SessionID == "" || c == nil || c.needsReview() || (!c.Replayable && len(c.args) == 0) || c.workspaceRoot == "" {
		return nil
	}
	words := p.directWords
	if len(words) == 0 {
		if !grantInput(p.InputJSON, c) {
			return nil
		}
		words = c.args
		if len(words) > 0 {
			if len(words) > 256 || strings.IndexFunc(c.Text, unicode.IsControl) >= 0 || slices.ContainsFunc(words, func(s string) bool { return s == "" || strings.IndexFunc(s, unicode.IsControl) >= 0 }) {
				return nil
			}
		} else {
			var ok bool
			words, ok = commandWords(c.Text)
			if !ok {
				return nil
			}
		}
	}
	launch, err := filepath.EvalSymlinks(c.Directory)
	if err != nil || launch != c.launchPath {
		return nil
	}
	launchInfo, err := fsident.Stat(launch)
	if err != nil || !launchInfo.IsDir() {
		return nil
	}
	dir, err := filepath.EvalSymlinks(c.TargetDir)
	if err != nil || !localTo(c.workspaceRoot, dir) {
		return nil
	}
	dirInfo, err := fsident.Stat(dir)
	if err != nil || !dirInfo.IsDir() {
		return nil
	}
	rootInfo, err := fsident.Stat(c.workspaceRoot)
	if err != nil || !rootInfo.IsDir() {
		return nil
	}
	for _, tr := range p.TargetRoots {
		if (*engine.Engine)(nil).VerifyRootIdentity(tr) != nil {
			return nil
		}
	}
	if len(words) > 2 && words[0] == "git" && words[1] == "-C" {
		if target := gitCwd(c.Directory, words); target == "" || target != c.TargetDir {
			return nil
		}
		words = append([]string{"git"}, words[3:]...)
	}
	g := CommandGrant{argv: len(c.args) > 0, Provider: p.Provider, Tool: p.ToolName, backend: p.backendID, root: c.workspaceRoot, scope: c.ScopeRoot,
		Project: c.Project, Directory: launch, TargetDir: dir, Kind: GrantExact, Command: c.Text,
		launchIdentity: launchInfo, dirIdentity: dirInfo, rootIdentity: rootInfo}
	isGit := len(words) >= 2 && words[0] == "git"
	if isGit && len(p.directWords) > 0 {
		g.Tool = "Gode Git"
	}
	if !isGit || words[1] != "add" && words[1] != "commit" {
		if !exactCommand(words) {
			return nil
		}
	}
	if !isGit && !hasGitMarker(dir) {
		return &g
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	repo, err := git.InspectCommandRepository(ctx, dir)
	if err != nil || !localTo(c.workspaceRoot, repo.Root) || !localTo(repo.Root, dir) {
		return nil
	}
	g.gitIdentity, err = fsident.Stat(repo.GitDir)
	if err != nil || !g.gitIdentity.IsDir() {
		return nil
	}
	g.Repository, g.Branch, g.gitDir = repo.Root, repo.Branch, repo.GitDir
	if !isGit {
		return &g
	}
	switch words[1] {
	case "add":
		args := words[2:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		g.Kind, g.Command = GrantGitAdd, ""
		g.Files = literalGitFiles(repo.Root, dir, args)
		if repo.CheckStagePaths(ctx, g.Files) != nil {
			return nil
		}
	case "commit":
		if !plainCommit(words[2:]) {
			return nil
		}
		staged, err := repo.StagedCommandPaths(ctx)
		if err != nil {
			return nil
		}
		g.Kind, g.Command = GrantGitCommit, ""
		g.Files = literalGitFiles(repo.Root, repo.Root, staged)
	default:
		return &g
	}
	if len(g.Files) == 0 {
		return nil
	}
	return &g
}

// bindCommandTargetRoots captures the physical RootIdentity for every target
// directory associated with a command approval card (including Command.TargetDir,
// Command.Directory, Command.workspaceRoot, and explicit dirs), merges them into
// p.TargetRoots, and attaches/composes a live physical verifier on p.VerifyTargets.
func bindCommandTargetRoots(e *engine.Engine, p *PendingApproval, dirs ...string) {
	bindCommandTargetRootsWithGuard(e, nil, p, dirs...)
}

func bindCommandTargetRootsWithGuard(e *engine.Engine, guard *TurnGuard, p *PendingApproval, dirs ...string) {
	if p == nil {
		return
	}
	seenCanon := make(map[string]bool, len(p.TargetRoots)+len(dirs)+2)
	merged := make([]engine.RootIdentity, 0, len(p.TargetRoots)+len(dirs)+2)
	addRootID := func(id engine.RootIdentity, err error) {
		if err != nil || !id.Active || id.CanonDir == "" {
			return
		}
		if seenCanon[id.CanonDir] {
			return
		}
		seenCanon[id.CanonDir] = true
		merged = append(merged, id)
	}
	for _, existing := range p.TargetRoots {
		addRootID(existing, nil)
	}

	type cmdDirCheck struct {
		rawDir   string
		canonDir string
		info     os.FileInfo
		root     engine.RootIdentity
	}
	var dirChecks []cmdDirCheck
	seenChecks := make(map[string]bool)

	addDir := func(d string) {
		if isEmptyFSPath(d) {
			return
		}
		var id engine.RootIdentity
		var err error
		if e != nil {
			id, err = e.CaptureRootIdentityForPath(d)
			if err != nil {
				id, err = e.CaptureRootIdentity(d)
			}
		} else {
			id, err = (*engine.Engine)(nil).CaptureRootIdentity(d)
		}
		if err != nil || !id.Active {
			return
		}
		addRootID(id, nil)
		if !seenChecks[d] {
			seenChecks[d] = true
			if resolved, rErr := filepath.EvalSymlinks(d); rErr == nil {
				resolved = filepath.Clean(resolved)
				if info, sErr := fsident.Stat(resolved); sErr == nil && info.IsDir() {
					dirChecks = append(dirChecks, cmdDirCheck{
						rawDir:   d,
						canonDir: resolved,
						info:     info,
						root:     id,
					})
				}
			}
		}
	}

	for _, d := range dirs {
		addDir(d)
	}
	if p.Command != nil {
		addDir(p.Command.TargetDir)
		addDir(p.Command.Directory)
		if p.Command.workspaceRoot != "" {
			addDir(p.Command.workspaceRoot)
		}
	}
	if len(merged) == 0 {
		return
	}
	p.TargetRoots = merged
	boundRoots := slices.Clone(merged)
	prevVerify := p.VerifyTargets
	p.VerifyTargets = func(vctx context.Context) bool {
		if vctx != nil && vctx.Err() != nil {
			return false
		}
		if prevVerify != nil && !prevVerify(vctx) {
			return false
		}
		for _, r := range boundRoots {
			if guard != nil {
				if err := guard.AuthorizeTargetRoot(e, r, true); err != nil {
					return false
				}
			} else if err := e.VerifyRootIdentity(r); err != nil {
				return false
			}
		}
		for _, dc := range dirChecks {
			curResolved, err := filepath.EvalSymlinks(dc.rawDir)
			if err != nil || filepath.Clean(curResolved) != dc.canonDir {
				return false
			}
			curInfo, err := os.Stat(curResolved)
			if err != nil || !curInfo.IsDir() || !os.SameFile(dc.info, curInfo) {
				return false
			}
			if dc.canonDir != dc.root.CanonDir {
				if err := e.VerifyPathInRootIdentity(dc.rawDir, dc.root); err != nil {
					return false
				}
			}
		}
		return true
	}
}

func commandRootAuthorizedForGuard(e *engine.Engine, guard *TurnGuard, dir string) bool {
	if guard == nil || !guard.ScopeBinding().Captured || e == nil || isEmptyFSPath(dir) {
		return true
	}
	id, err := e.CaptureRootIdentityForPath(dir)
	if err != nil {
		id, err = e.CaptureRootIdentity(dir)
		if err != nil {
			return false
		}
	}
	return guard.AuthorizeTargetRoot(e, id, true) == nil
}

// scopeDirectGitStagePlan derives optional single-repo CommandGrant scope
// directly from an immutable GitStagePlan (never re-parsing raw path strings).
// Multi-repo plans, whole-repo staging, deleted entries, and paths traversing
// in-repo symlinks remain plan-bound one-shot approvals (p.Grant == nil).
func (r TurnRequest) scopeDirectGitStagePlan(e *engine.Engine, p *PendingApproval, plan *engine.GitStagePlan) {
	if e == nil || p == nil || plan == nil {
		return
	}
	for _, rp := range plan.Repos() {
		if !commandRootAuthorizedForGuard(e, r.guard, rp.RootDir) {
			return
		}
		bindCommandTargetRootsWithGuard(e, r.guard, p, rp.RootDir)
	}
	_, rootDir, _, files, ok := plan.SingleRepoLiteralFiles()
	if !ok || len(files) == 0 {
		return
	}
	if !commandRootAuthorizedForGuard(e, r.guard, rootDir) {
		return
	}
	words := append([]string{"git", "add", "--"}, files...)
	input, _ := json.Marshal(map[string]string{"cwd": rootDir, "command": p.ToolName + " " + p.InputJSON})
	p.Command = r.commandContext(string(input))
	p.directWords = words
	p.Provider = "Gode"
	p.backendID = r.approvalBackendID
	p.canRemember = r.schedulePermission == "" && !r.DisableTools && r.Mode != ModeAsk && r.Mode != ModePlan && r.Approval != ApprovalReadOnly
	bindCommandTargetRootsWithGuard(e, r.guard, p, rootDir)
}

// Match structured in-process tools against the same scopes as shell
// requests. Keep the original tool name and JSON visible. Only a verified
// single repository is eligible, and a Gode tool never matches a shell rule.
func (r TurnRequest) scopeDirectCommand(e *engine.Engine, p *PendingApproval, raw map[string]any) {
	if p == nil {
		return
	}
	root, _ := raw["root"].(string)
	var dir string
	var extraDirs []string
	var words []string
	switch p.ToolName {
	case "git_stage":
		if e == nil {
			return
		}
		strPaths, stageRoot, err := parseStrictGitStageArgs(raw)
		if err != nil {
			return
		}
		if r.guard != nil {
			if err := authorizeGitStageInputs(e, r.guard, stageRoot, strPaths); err != nil {
				return
			}
		}
		plan, err := e.PrepareGitStage(context.Background(), stageRoot, strPaths)
		if err != nil {
			return
		}
		r.scopeDirectGitStagePlan(e, p, plan)
		return
	case "git_commit":
		if e == nil {
			return
		}
		target, err := e.ResolveWorkspaceRoot(root)
		if err != nil || !commandRootAuthorizedForGuard(e, r.guard, target.Dir) {
			return
		}
		dir = target.Dir
		msg, _ := raw["message"].(string)
		words = []string{"git", "commit", "-m", msg}
	case "go_test_run", "go_build", "go_vet":
		if e == nil {
			return
		}
		pkg, _ := raw["package"].(string)
		target, pkg, err := e.ResolveRootAndPackage(root, pkg)
		if err != nil || !commandRootAuthorizedForGuard(e, r.guard, target.Dir) {
			return
		}
		dir = target.Dir
		if sub := splitGoPkgTargetSubdir(pkg); sub != "" {
			cand := filepath.Join(target.Dir, sub)
			if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
				if r.guard != nil {
					if _, gErr := r.guard.AuthorizePath(e, cand, false, true); gErr != nil {
						return
					}
				}
				extraDirs = append(extraDirs, cand)
			}
		}
		if pkg == "" {
			pkg = "./..."
		}
		kind := strings.TrimPrefix(p.ToolName, "go_")
		if kind == "test_run" {
			kind = "test"
		}
		// The exact key includes every option in the original JSON below.
		words = []string{"go", kind, pkg}
	case "go_profile":
		if e != nil {
			pkg, _ := raw["package"].(string)
			if target, localPkg, err := e.ResolveRootAndPackage(root, pkg); err == nil && commandRootAuthorizedForGuard(e, r.guard, target.Dir) {
				dirs := []string{target.Dir}
				if sub := splitGoPkgTargetSubdir(localPkg); sub != "" {
					cand := filepath.Join(target.Dir, sub)
					if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
						dirs = append(dirs, cand)
					}
				}
				bindCommandTargetRootsWithGuard(e, r.guard, p, dirs...)
			}
		}
		return
	case "debug_launch":
		if e != nil {
			prog, _ := raw["program"].(string)
			if target, localProg, err := e.ResolveRootAndPackage(root, prog); err == nil && commandRootAuthorizedForGuard(e, r.guard, target.Dir) {
				dirs := []string{target.Dir}
				if sub := splitGoPkgTargetSubdir(localProg); sub != "" {
					cand := filepath.Join(target.Dir, sub)
					if info, statErr := os.Stat(cand); statErr == nil && info.IsDir() {
						dirs = append(dirs, cand)
					}
				}
				bindCommandTargetRootsWithGuard(e, r.guard, p, dirs...)
			} else if target, err := e.ResolveWorkspaceRoot(root); err == nil && commandRootAuthorizedForGuard(e, r.guard, target.Dir) {
				bindCommandTargetRootsWithGuard(e, r.guard, p, target.Dir)
			}
		}
		return
	default:
		if p.Command != nil {
			bindCommandTargetRootsWithGuard(e, r.guard, p)
		} else if isCommandTool(p.ToolName, "") && strings.TrimSpace(p.InputJSON) != "" {
			if cmd := r.commandContext(p.InputJSON); cmd != nil {
				bindCommandTargetRootsWithGuard(e, r.guard, p, cmd.TargetDir, cmd.Directory, cmd.workspaceRoot)
			}
		}
		return
	}
	input, _ := json.Marshal(map[string]string{"cwd": dir, "command": p.ToolName + " " + p.InputJSON})
	p.Command = r.commandContext(string(input))
	p.directWords = words
	p.Provider = "Gode"
	p.backendID = r.approvalBackendID
	p.canRemember = r.schedulePermission == "" && !r.DisableTools && r.Mode != ModeAsk && r.Mode != ModePlan && r.Approval != ApprovalReadOnly
	bindCommandTargetRootsWithGuard(e, r.guard, p, append([]string{dir}, extraDirs...)...)
}
