package ai

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"gode/internal/config"
)

// ModelOption describes one selectable model inside the AI Sidebar Session Settings Popover.
type ModelOption struct {
	ID         string
	Label      string
	ResolvedID string // exact backing version/model ID (e.g. "claude-opus-5-5", "gpt-6.2-astra")
	Badge      string
	Efforts    []string // supported reasoning effort levels for this model (empty = no effort control)
	FastTier   string   // non-empty ("fast" / "priority") when this model supports Fast Mode
}

var (
	claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	openaiEfforts = []string{"minimal", "low", "medium", "high", "xhigh"}
	acpEfforts    = []string{"low", "medium", "high"}
)

// RecommendedModels returns concise, deduplicated model choices with exact per-model
// Effort levels and FastTier capabilities (matching Claude Code / ACP / OpenAI / Codex).
func RecommendedModels(backendID string, kind BackendKind, preset *config.AIProviderPreset, liveFetched []string) []ModelOption {
	if kind == BackendClaudeCLI || backendID == "claude_cli" {
		return []ModelOption{
			{ID: "", Label: "默认 (CLI 托管)", Efforts: claudeEfforts, FastTier: "fast"},
			{ID: "opus", Label: "Opus", Badge: "旗舰", Efforts: claudeEfforts, FastTier: "fast"},
			{ID: "sonnet", Label: "Sonnet", Badge: "推荐", Efforts: claudeEfforts, FastTier: "fast"},
			{ID: "haiku", Label: "Haiku", Badge: "轻量"},
		}
	}
	if kind == BackendACP || strings.HasPrefix(backendID, "acp:") {
		out := []ModelOption{
			{ID: "", Label: "默认 (ACP 托管)", Efforts: acpEfforts},
		}
		seen := map[string]bool{"": true}
		for _, m := range liveFetched {
			id := strings.TrimSpace(m)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, ModelOption{ID: id, Label: id, Efforts: acpEfforts})
		}
		return out
	}

	seen := make(map[string]bool)
	var out []ModelOption
	add := func(id, badge string, efforts []string, fastTier string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, ModelOption{ID: id, Label: id, Badge: badge, Efforts: efforts, FastTier: fastTier})
	}

	hint := strings.ToLower(backendID)
	if preset != nil {
		hint += " " + strings.ToLower(preset.Name+" "+preset.BaseURL)
	}
	isOllama := strings.Contains(hint, "ollama") || strings.Contains(hint, "11434")
	isDeepSeek := strings.Contains(hint, "deepseek")
	isGemini := strings.Contains(hint, "gemini") || strings.Contains(hint, "generativelanguage")

	effortsForID := func(id string) ([]string, string) {
		low := strings.ToLower(id)
		if isOllama {
			if strings.Contains(low, "r1") || strings.Contains(low, "qwq") || strings.Contains(low, "think") {
				return []string{"low", "medium", "high"}, ""
			}
			return nil, ""
		}
		if isDeepSeek {
			if strings.Contains(low, "reasoner") || strings.Contains(low, "r1") {
				return []string{"low", "medium", "high"}, ""
			}
			return nil, ""
		}
		if isGemini {
			return []string{"low", "medium", "high"}, ""
		}
		if strings.HasPrefix(low, "gpt-5") || strings.HasPrefix(low, "o1") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4") || strings.Contains(low, "codex") {
			return openaiEfforts, "priority"
		}
		return nil, "priority"
	}

	if preset != nil && strings.TrimSpace(preset.Model) != "" {
		ef, ft := effortsForID(preset.Model)
		add(preset.Model, "预设", ef, ft)
	}
	for _, m := range liveFetched {
		ef, ft := effortsForID(m)
		add(m, "", ef, ft)
	}

	switch {
	case isDeepSeek:
		add("deepseek-chat", "推荐", nil, "")
		add("deepseek-reasoner", "推理", []string{"low", "medium", "high"}, "")
	case isGemini:
		add("gemini-2.5-pro", "旗舰", []string{"low", "medium", "high"}, "")
		add("gemini-2.5-flash", "快速", []string{"low", "medium", "high"}, "")
	case isOllama:
		add("qwen2.5-coder:14b", "推荐", nil, "")
		add("deepseek-r1:14b", "推理", []string{"low", "medium", "high"}, "")
	default:
		add("gpt-5.4", "推荐", openaiEfforts, "priority")
		add("gpt-5", "", openaiEfforts, "priority")
		add("gpt-5-mini", "快速", openaiEfforts, "priority")
		add("o3", "推理", openaiEfforts, "priority")
		add("gpt-4.1", "", nil, "priority")
	}
	return out
}

// RecommendedModelsForBackend enriches RecommendedModels with any live model
// catalog discovered dynamically by a ClaudeCLIBackend or ACPBackend during
// probe or session initialization.
func RecommendedModelsForBackend(b Backend, preset *config.AIProviderPreset, liveFetched []string) []ModelOption {
	if cb, ok := b.(*ClaudeCLIBackend); ok {
		dyn := cb.AvailableModels()
		if len(dyn) > 0 {
			defLabel := "默认 (CLI 托管)"
			defResolved := ""
			defEfforts := claudeEfforts
			defFast := "fast"
			cur := strings.TrimSpace(cb.CurrentModel())
			for _, m := range dyn {
				if (cur != "" && (strings.EqualFold(m.ResolvedID, cur) || strings.EqualFold(m.ID, cur))) || m.Badge == "默认" {
					defLabel = "默认 (" + m.Label + ")"
					defResolved = m.ResolvedID
					defEfforts = m.Efforts
					defFast = m.FastTier
					break
				}
			}
			out := make([]ModelOption, 0, len(dyn)+1)
			out = append(out, ModelOption{
				ID:         "",
				Label:      defLabel,
				ResolvedID: defResolved,
				Efforts:    defEfforts,
				FastTier:   defFast,
			})
			out = append(out, dyn...)
			return out
		}
	}
	if ab, ok := b.(*ACPBackend); ok {
		dyn := ab.AvailableModels()
		if len(dyn) > 0 {
			defaultEfforts := acpEfforts
			if len(dyn[0].Efforts) > 0 {
				defaultEfforts = dyn[0].Efforts
			}
			defLabel := "默认 (ACP 托管)"
			defResolved := ""
			if cur := strings.TrimSpace(ab.CurrentModel()); cur != "" {
				defResolved = cur
				for _, m := range dyn {
					if strings.EqualFold(m.ID, cur) && m.Label != "" {
						defLabel = "默认 (" + m.Label + ")"
						break
					}
				}
			}
			out := make([]ModelOption, 0, len(dyn)+1)
			out = append(out, ModelOption{
				ID:         "",
				Label:      defLabel,
				ResolvedID: defResolved,
				Efforts:    defaultEfforts,
				FastTier:   dyn[0].FastTier,
			})
			out = append(out, dyn...)
			return out
		}
	}
	if b == nil {
		return RecommendedModels("", "", preset, liveFetched)
	}
	return RecommendedModels(b.ID(), b.Kind(), preset, liveFetched)
}

// EffortsForModel returns the supported effort levels and FastTier for the
// selected model on backendID/kind (falling back cleanly for custom model IDs).
func EffortsForModel(models []ModelOption, backendKind BackendKind, modelID string) ([]string, string) {
	chosen := strings.TrimSpace(modelID)
	for _, m := range models {
		if strings.EqualFold(m.ID, chosen) {
			return m.Efforts, m.FastTier
		}
	}
	// Custom model ID entered by user: expose full sensible effort levels!
	if backendKind == BackendClaudeCLI {
		if strings.Contains(strings.ToLower(chosen), "haiku") {
			return nil, ""
		}
		return claudeEfforts, "fast"
	}
	if backendKind == BackendACP {
		return acpEfforts, ""
	}
	return openaiEfforts, "priority"
}

// SlashCommand describes one `/` slash command shown in the AI Composer palette.
type SlashCommand struct {
	Name             string   // without leading '/', e.g. "plan", "model", "review"
	Aliases          []string // optional aliases without leading '/'
	Category         string   // "内置操作", "快捷任务", "本地命令", "技能 (Skill)", "CLI 命令"
	Description      string
	ArgsHint         string // e.g. "[model]", "[task]"
	Source           string // "builtin", "claude_cmd", "skill", "cli"
	FilePath         string // backing .md or SKILL.md path if local
	SendAsPrompt     bool   // true if selecting executes/populates a prompt turn
	ManualOnly       bool   // user can invoke explicitly, omit from model-discovered skills
	localBase        string // containing workspace or home for bounded re-reads
	skillDescription string // header metadata only, never instructions from the body
}

// BuiltinSlashCommands returns Gode's built-in IDE slash commands.
func BuiltinSlashCommands() []SlashCommand {
	return []SlashCommand{
		{Name: "model", Category: "控制", ArgsHint: "[模型名]", Description: "切换 AI 模型或打开会话设置", Source: "builtin"},
		{Name: "effort", Category: "控制", ArgsHint: "[default|minimal|low|medium|high|xhigh|max]", Description: "调整模型思考强度", Source: "builtin"},
		{Name: "fast", Category: "控制", ArgsHint: "[on|off]", Description: "开启/关闭 Fast 低延迟加速模式", Source: "builtin"},
		{Name: "permission", Aliases: []string{"perm", "mode"}, Category: "控制", ArgsHint: "[review|auto|bypass|dontAsk]", Description: "切换权限策略（缓冲审阅 / 自动放行 / 跳过确认 / 不询问）", Source: "builtin"},
		{Name: "mcp", Category: "控制", ArgsHint: "[status|auth <名称>|reconnect [名称]|settings]", Description: "查看、授权、重连或打开 MCP 设置", Source: "builtin"},
		{Name: "agent", Category: "模式", Description: "切换到 Agent 编码模式（读写缓冲区、LSP、测试、调试）", Source: "builtin"},
		{Name: "delegate", Category: "任务", ArgsHint: "<子任务>", Description: "指定子代理任务，由主 Agent 验证和汇总", Source: "builtin", SendAsPrompt: true},
		{Name: "plan", Category: "模式", ArgsHint: "[任务]", Description: "切换到 Plan 只读规划模式，或直接针对任务制定方案", Source: "builtin", SendAsPrompt: true},
		{Name: "ask", Category: "模式", ArgsHint: "[问题]", Description: "切换到 Ask 只读问答模式", Source: "builtin", SendAsPrompt: true},
		{Name: "review", Category: "快捷任务", ArgsHint: "[重点]", Description: "审查当前 Git 未提交改动与潜在风险", Source: "builtin", SendAsPrompt: true},
		{Name: "test", Category: "快捷任务", ArgsHint: "[说明]", Description: "诊断并修复失败的 Go 测试用例", Source: "builtin", SendAsPrompt: true},
		{Name: "fix", Category: "快捷任务", ArgsHint: "[说明]", Description: "检查并修复当前文件或工作区 gopls 诊断错误", Source: "builtin", SendAsPrompt: true},
		{Name: "explain", Category: "快捷任务", ArgsHint: "[说明]", Description: "解析当前打开文件或选区的架构与关键路径", Source: "builtin", SendAsPrompt: true},
		{Name: "debug", Category: "快捷任务", ArgsHint: "[说明]", Description: "结合 Delve 暂停调用栈与局部变量排查问题", Source: "builtin", SendAsPrompt: true},
		{Name: "diff", Category: "快捷任务", ArgsHint: "[说明]", Description: "总结当前 Git Diff 变更并生成提交说明建议", Source: "builtin", SendAsPrompt: true},
		{Name: "compact", Category: "会话", Description: "压缩总结当前上下文以节省 Token", Source: "builtin"},
		{Name: "new", Aliases: []string{"clear"}, Category: "会话", Description: "清空面板并新建空白对话", Source: "builtin"},
		{Name: "import", Category: "会话", Description: "按项目导入本机 Claude / Codex 历史对话", Source: "builtin"},
		{Name: "fork", Category: "会话", Description: "从当前对话创建一个新分支继续探索", Source: "builtin"},
		{Name: "export", Category: "会话", Description: "导出当前对话为 Markdown 到剪贴板", Source: "builtin"},
		{Name: "help", Category: "控制", Description: "查看全部 `/` 命令与快捷键说明", Source: "builtin"},
	}
}

// DiscoverSlashCommands keeps built-ins first, then each workspace in
// order, then user-home commands and skills, then CLI-reported commands.
func DiscoverSlashCommands(workspaceRoots []string, cliCommands []string) []SlashCommand {
	out := BuiltinSlashCommands()
	seen := make(map[string]bool, len(out)+16)
	for _, cmd := range out {
		seen[strings.ToLower(cmd.Name)] = true
		for _, al := range cmd.Aliases {
			seen[strings.ToLower(al)] = true
		}
	}

	home, _ := os.UserHomeDir()
	searchDirs := make([]string, 0, len(workspaceRoots)+1)
	for _, r := range workspaceRoots {
		if strings.TrimSpace(r) != "" {
			searchDirs = append(searchDirs, r)
		}
	}
	if home != "" {
		searchDirs = append(searchDirs, home)
	}

	var discovered []SlashCommand

	for _, base := range searchDirs {
		root, err := os.OpenRoot(base)
		if err != nil {
			continue
		}
		for _, dir := range []string{".claude/commands", ".agents/skills", ".agent/skills", ".claude/skills"} {
			if !agentDirectory(root, filepath.Dir(dir)) || !agentDirectory(root, dir) {
				continue
			}
			entries, err := fs.ReadDir(root.FS(), dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				cmd, ok := localSlashCommand(root, dir, entry)
				if !ok || seen[strings.ToLower(cmd.Name)] {
					continue
				}
				seen[strings.ToLower(cmd.Name)] = true
				if len(cmd.Aliases) > 0 {
					alias := strings.ToLower(cmd.Aliases[0])
					if seen[alias] {
						cmd.Aliases = nil
					}
					seen[alias] = true
				}
				discovered = append(discovered, cmd)
			}
		}
		root.Close()
	}

	for _, raw := range cliCommands {
		name := strings.TrimPrefix(strings.TrimSpace(raw), "/")
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		discovered = append(discovered, SlashCommand{
			Name:         name,
			Category:     "CLI 命令",
			Description:  "CLI / ACP 内置命令",
			Source:       "cli",
			SendAsPrompt: true,
		})
	}

	sort.Slice(discovered, func(i, j int) bool {
		if discovered[i].Category != discovered[j].Category {
			return discovered[i].Category < discovered[j].Category
		}
		return discovered[i].Name < discovered[j].Name
	})
	return append(out, discovered...)
}

const (
	maxLocalPromptBytes   = 128 << 10
	maxLocalMetadataBytes = 8 << 10
)

type skillHeader struct {
	Name                   string
	Description            string
	ArgsHint               string `yaml:"argument-hint"`
	DisableModelInvocation bool   `yaml:"disable-model-invocation"`
	AllowImplicit          *bool  `yaml:"allow_implicit_invocation"`
}

func (h skillHeader) manualOnly(root *os.Root, rel string) bool {
	if h.DisableModelInvocation || h.AllowImplicit != nil && !*h.AllowImplicit {
		return true
	}
	if !strings.EqualFold(filepath.Base(rel), "SKILL.md") {
		return false
	}
	// Codex skills can opt out in a sibling policy file. Only an absent
	// file implies the default policy; unreadable policies stay manual.
	sidecar := filepath.Join(filepath.Dir(rel), "agents", "openai.yaml")
	data, err := readSlashFile(root, sidecar, maxLocalMetadataBytes+utf8.UTFMax)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var settings struct {
		Policy struct {
			AllowImplicit *bool `yaml:"allow_implicit_invocation"`
		}
	}
	if err != nil || len(data) > maxLocalMetadataBytes || yaml.Unmarshal([]byte(data), &settings) != nil {
		return true
	}
	return settings.Policy.AllowImplicit != nil && !*settings.Policy.AllowImplicit
}

// Parse only the fenced YAML preamble. A malformed or incomplete header
// must not silently expose a manual-only skill to the model.
func splitSkillMarkdown(text string) (skillHeader, string) {
	text = strings.TrimPrefix(text, "\ufeff")
	first, rest, _ := strings.Cut(text, "\n")
	if strings.TrimSpace(first) != "---" {
		return skillHeader{}, text
	}
	for remaining := rest; remaining != ""; {
		line, after, _ := strings.Cut(remaining, "\n")
		if strings.TrimSpace(line) == "---" {
			var meta skillHeader
			if err := yaml.Unmarshal([]byte(rest[:len(rest)-len(remaining)]), &meta); err != nil {
				meta = skillHeader{DisableModelInvocation: true}
			}
			return meta, after
		}
		remaining = after
	}
	return skillHeader{DisableModelInvocation: true}, text
}

func validSlashName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\") {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) < 0
}

func localSlashCommand(root *os.Root, dir string, ent fs.DirEntry) (SlashCommand, bool) {
	var cmd SlashCommand
	leaf := ent.Name()
	if strings.HasPrefix(leaf, ".") {
		return cmd, false
	}
	rel := filepath.Join(dir, leaf)
	name := strings.TrimSuffix(leaf, filepath.Ext(leaf))
	isSkill := dir != ".claude/commands"
	isDir := ent.IsDir()
	if ent.Type()&os.ModeSymlink != 0 {
		info, err := root.Stat(rel)
		if err != nil {
			return cmd, false
		}
		isDir = info.IsDir()
	}
	if isSkill && isDir {
		name = leaf
		rel = filepath.Join(rel, "SKILL.md")
	} else if !strings.EqualFold(filepath.Ext(leaf), ".md") || isDir {
		return cmd, false
	} else if isSkill {
		switch strings.ToLower(name) {
		case "readme", "license", "changelog", "index", "skill":
			return cmd, false
		}
	}
	raw, err := readSlashFile(root, rel, maxLocalMetadataBytes)
	if err != nil {
		return cmd, false
	}
	meta, body := splitSkillMarkdown(raw)
	cmd = SlashCommand{
		Name: name, FilePath: filepath.Join(root.Name(), rel), localBase: root.Name(),
		Source: "claude_cmd", Category: "本地命令", SendAsPrompt: true,
		ArgsHint: truncatePreview(meta.ArgsHint, 52),
	}
	fallback := "Claude 自定义命令"
	if isSkill {
		cmd.Source, cmd.Category, fallback = "skill", "技能 (Skill)", "Agent Skill"
		cmd.ManualOnly = meta.manualOnly(root, rel)
		cmd.skillDescription = truncatePreview(meta.Description, 512)
		if declared := strings.TrimSpace(meta.Name); validSlashName(declared) && !strings.EqualFold(name, declared) {
			if validSlashName(name) {
				cmd.Aliases = []string{name}
			}
			cmd.Name = declared
		}
	}
	if !validSlashName(cmd.Name) {
		return SlashCommand{}, false
	}
	desc := strings.TrimSpace(meta.Description)
	if desc == "" {
		for line := range strings.Lines(body) {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") && line != "---" {
				desc = line
				break
			}
		}
	}
	if desc == "" {
		desc = fallback
	}
	cmd.Description = truncatePreview(desc, 52)
	return cmd, true
}

func agentDirectory(root *os.Root, rel string) bool {
	info, err := root.Lstat(filepath.FromSlash(rel))
	return err == nil && info.IsDir()
}

// Keep discovery and invocation rooted in the original workspace even if
// a symlink changes between opening the slash menu and selecting a skill.
func readSlashFile(root *os.Root, rel string, limit int) (string, error) {
	if limit <= 0 {
		return "", errors.New("invalid file limit")
	}
	// Permit a linked skill directory within the root, but never follow a
	// file link that disguises an unrelated file as a skill or rule.
	info, err := root.Lstat(rel)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("expected a non-empty regular command file")
	}
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", errors.New("instruction file changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return "", err
	}
	if len(raw) > limit {
		end := limit
		for end > limit-utf8.UTFMax && end > 0 && !utf8.RuneStart(raw[end]) {
			end--
		}
		raw = raw[:end]
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", errors.New("invalid command text")
	}
	return string(raw), nil
}

// ParseSlashInput parses an input starting with `/` into (commandName, args, ok).
func ParseSlashInput(input string) (string, string, bool) {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	rest := trimmed[1:]
	if rest == "" {
		return "", "", true
	}
	idx := strings.IndexAny(rest, " \t\n\r")
	if idx < 0 {
		return strings.ToLower(rest), "", true
	}
	return strings.ToLower(rest[:idx]), strings.TrimSpace(rest[idx+1:]), true
}

// ParseMCPSubcommand parses the arguments following `/mcp` into a lowercased
// subcommand and a target server name, preserving exact case and internal
// whitespace of targetName (stripping only outer whitespace or matching quotes).
func ParseMCPSubcommand(args string) (sub string, targetName string) {
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		return "", ""
	}
	idx := strings.IndexAny(trimmed, " \t\n\r")
	if idx < 0 {
		return strings.ToLower(trimmed), ""
	}
	sub = strings.ToLower(trimmed[:idx])
	rest := strings.TrimSpace(trimmed[idx+1:])
	if len(rest) >= 2 && ((rest[0] == '"' && rest[len(rest)-1] == '"') || (rest[0] == '\'' && rest[len(rest)-1] == '\'')) {
		rest = rest[1 : len(rest)-1]
	}
	return sub, rest
}

// FilterSlashCommands filters commands by prefix/substring match against query (without '/').
func FilterSlashCommands(all []SlashCommand, query string) []SlashCommand {
	q := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(query, "/")))
	if q == "" {
		return all
	}
	var prefixHits, subHits []SlashCommand
	for _, cmd := range all {
		nameL := strings.ToLower(cmd.Name)
		matchedPrefix := strings.HasPrefix(nameL, q)
		matchedSub := strings.Contains(nameL, q) || strings.Contains(strings.ToLower(cmd.Description), q)
		for _, al := range cmd.Aliases {
			alL := strings.ToLower(al)
			if strings.HasPrefix(alL, q) {
				matchedPrefix = true
			} else if strings.Contains(alL, q) {
				matchedSub = true
			}
		}
		if matchedPrefix {
			prefixHits = append(prefixHits, cmd)
		} else if matchedSub {
			subHits = append(subHits, cmd)
		}
	}
	return append(prefixHits, subHits...)
}

// ReadPrompt reloads a local skill or command and expands its arguments.
// The caller can preserve the draft if the selected file is no longer valid.
func (cmd SlashCommand) ReadPrompt(userArgs string) (string, error) {
	return cmd.readPrompt(userArgs, false)
}

// Automatic invocation must opt out immediately if the user changed a
// skill after the provider received its catalog.
func (cmd SlashCommand) readSkillPrompt(userArgs string) (string, error) {
	if cmd.Source != "skill" || cmd.ManualOnly || cmd.localBase == "" {
		return "", errors.New("skill is not available for automatic invocation")
	}
	return cmd.readPrompt(userArgs, true)
}

func (cmd SlashCommand) readPrompt(userArgs string, automatic bool) (string, error) {
	base := cmd.localBase
	if base == "" {
		base = filepath.Dir(cmd.FilePath)
	}
	rel, err := filepath.Rel(base, cmd.FilePath)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if cmd.localBase != "" {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) < 3 || !agentDirectory(root, parts[0]) || !agentDirectory(root, filepath.Join(parts[:2]...)) {
			return "", errors.New("command directory is unavailable")
		}
	}
	text, err := readSlashFile(root, rel, maxLocalPromptBytes+utf8.UTFMax)
	if err != nil {
		return "", err
	}
	if len(text) > maxLocalPromptBytes {
		return "", errors.New("command exceeds 128 KiB")
	}
	meta, body := splitSkillMarkdown(text)
	if automatic && meta.manualOnly(root, rel) {
		return "", errors.New("skill requires explicit invocation")
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return "", errors.New("empty command body")
	}
	const token = "$ARGUMENTS"
	if count := strings.Count(body, token); count > 0 {
		if len(userArgs) > (maxLocalPromptBytes-len(body))/count+len(token) {
			return "", errors.New("expanded command exceeds 128 KiB")
		}
		return strings.ReplaceAll(body, token, userArgs), nil
	}
	if strings.TrimSpace(userArgs) != "" {
		const request = "\n\nUser request:\n"
		if len(userArgs) > maxLocalPromptBytes-len(body)-len(request) {
			return "", errors.New("expanded command exceeds 128 KiB")
		}
		body += request + userArgs
	}
	return body, nil
}

// ReadLocalCommandPrompt preserves the legacy fallback for callers with a
// plain file path. Prefer SlashCommand.ReadPrompt for a discovered command.
func ReadLocalCommandPrompt(filePath, userArgs string) string {
	body, err := (SlashCommand{FilePath: filePath}).ReadPrompt(userArgs)
	if err != nil {
		return userArgs
	}
	return body
}
