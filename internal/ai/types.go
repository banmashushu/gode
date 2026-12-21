package ai

import (
	"context"
	"strings"
	"time"

	"gode/internal/engine"
)

// BackendKind identifies the protocol / transport used by an AI backend.
type BackendKind string

const (
	BackendClaudeCLI    BackendKind = "claude_cli"
	BackendACP          BackendKind = "acp" // Agent Client Protocol stdio CLIs (Antigravity, Cursor, Codex ACP, OpenCode, Gemini, etc.)
	BackendOpenAICompat BackendKind = "openai"
)

// AgentMode controls what capabilities the AI Agent is allowed to use.
type AgentMode string

const (
	ModeAgent AgentMode = "agent" // full read/write/LSP/test/debug tools
	ModePlan  AgentMode = "plan"  // read-only investigation & implementation planning
	ModeAsk   AgentMode = "ask"   // Q&A over context without running mutating tools
)

// ApprovalPolicy controls when built-in Agent tool executions pause for user approval.
type ApprovalPolicy string

const (
	ApprovalReview   ApprovalPolicy = "review"  // buffer edits + checkpoints; prompt on exec/debug/outside-scope (CLI: acceptEdits)
	ApprovalAuto     ApprovalPolicy = "auto"    // auto-approve all tools within workspace (CLI: auto)
	ApprovalBypass   ApprovalPolicy = "bypass"  // bypass all confirmation prompts (CLI: bypassPermissions)
	ApprovalReadOnly ApprovalPolicy = "dontAsk" // never prompt; allow read-only/safe ops, deny risky writes (CLI: dontAsk)
)

// BackendCapabilities describes what UI indicators a backend honestly supports.
type BackendCapabilities struct {
	SupportsTokenCount   bool   `json:"supports_token_count"`
	SupportsNativeResume bool   `json:"supports_native_resume"`
	SupportsDirectTools  bool   `json:"supports_direct_tools"`
	SupportsEffort       bool   `json:"supports_effort"`
	SupportsServiceTier  bool   `json:"supports_service_tier"` // Fast Mode (priority / fast)
	PermissionModeLabel  string `json:"permission_mode_label"` // e.g. "经 Gode MCP 缓冲审阅" or "缓冲审阅"
}

// IsFastServiceTier reports whether tier activates a backend's low-latency Fast Mode
// (e.g. "fast" on Codex/Claude or "priority" on OpenAI).
func IsFastServiceTier(tier string) bool {
	t := strings.ToLower(strings.TrimSpace(tier))
	return t != "" && t != "default" && t != "standard" && t != "flex"
}

// ContextAttachment represents one @-attached IDE context chip (or image/screenshot)
// on a user prompt.
type ContextAttachment struct {
	Kind       string `json:"kind"`                  // "file", "selection", "diagnostics", "git_diff", "debug_state", "test_failure", "root_scope", "image"
	Label      string `json:"label"`                 // compact UI chip label, e.g. "beta/beta.go:L5-L14" or "截图 1 (PNG)"
	Path       string `json:"path,omitempty"`        // virtual or absolute path
	StartLine  int    `json:"start_line,omitempty"`  // 1-based
	EndLine    int    `json:"end_line,omitempty"`    // 1-based
	Content    string `json:"content,omitempty"`     // resolved text snippet injected into prompt
	PathOnly   bool   `json:"path_only,omitempty"`   // a local file reference without inline data
	Truncated  bool   `json:"truncated,omitempty"`   // only a prefix of the selected file was included
	MimeType   string `json:"mime_type,omitempty"`   // for Kind == "image", e.g. "image/png", "image/jpeg"
	ImagePath  string `json:"image_path,omitempty"`  // local temp/disk path to image bytes
	DataBase64 string `json:"data_base64,omitempty"` // optional inline base64 payload (omitted when backed by ImagePath)
}

// PlanStep represents one structured step reported by an AI Agent (via ACP `plan`,
// Claude `TodoWrite`, or direct `update_plan` tool).
type PlanStep struct {
	Title  string `json:"title"`
	Status string `json:"status"` // pending, in_progress, done, failed, cancelled, interrupted
}

// SubagentRun is one delegated task within a single assistant reply.
// Progress updates use the same ID and may omit unchanged fields.
type SubagentRun struct {
	replacesID string // one event only: this provider run supersedes an earlier row
	ID         string `json:"id"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status"`
	Detail     string `json:"detail,omitempty"`
	Result     string `json:"result,omitempty"`
}

// BackgroundTask is an observed, finite job owned by a live provider turn.
// Keep it local to that turn. Reopening history must not revive a spinner.
type BackgroundTask struct {
	ID, ToolID, Kind      string
	Title, Status, Detail string
	runID                 string
}

// QuestionOption is one clickable choice in an interactive AI follow-up question card.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// PendingQuestion describes an interactive question posed by an AI Agent waiting
// for the user to choose an option or enter a custom answer.
type PendingQuestion struct {
	ID          string           `json:"id"`
	SessionID   string           `json:"session_id"`
	Header      string           `json:"header,omitempty"`
	Question    string           `json:"question"`
	Options     []QuestionOption `json:"options,omitempty"`
	AllowMulti  bool             `json:"allow_multi,omitempty"`
	RequestedAt time.Time        `json:"requested_at"`
}

// EventKind identifies one streaming UI event emitted during an Agent turn.
type EventKind string

const (
	EventSessionInit      EventKind = "session_init"
	EventMCPStatus        EventKind = "mcp_status"
	EventThinkingDelta    EventKind = "thinking_delta"
	EventTextDelta        EventKind = "text_delta"
	EventToolStart        EventKind = "tool_start"
	EventToolProgress     EventKind = "tool_progress"
	EventToolDone         EventKind = "tool_done"
	EventPlanUpdate       EventKind = "plan_update"
	EventPlanProposal     EventKind = "plan_proposal"
	EventSubagentUpdate   EventKind = "subagent_update"
	EventBackgroundUpdate EventKind = "background_update"
	EventAgentRecovery    EventKind = "agent_recovery"
	EventPromptSuggestion EventKind = "prompt_suggestion"
	EventUserInjected     EventKind = "user_injected"
	EventUsage            EventKind = "usage"
	EventError            EventKind = "error"
	EventDone             EventKind = "done"
)

// QueuedPrompt represents one follow-up user message submitted while a turn is
// actively running, waiting to be folded into the conversation without
// interrupting in-flight work.
type QueuedPrompt struct {
	ID          string              `json:"id"`
	Text        string              `json:"text"`
	Attachments []ContextAttachment `json:"attachments,omitempty"`
	QueuedAt    time.Time           `json:"queued_at"`
	Delivering  bool                `json:"delivering,omitempty"` // already written to live backend stream, awaiting boundary ack
}

// Event is the unified streaming event emitted by every AI backend (Claude CLI,
// OpenAI-compatible direct API, etc.) to update the session store and MyGo UI.
type Event struct {
	Kind EventKind `json:"kind"`

	// SessionInit / MCPStatus
	CLISessionID  string            `json:"cli_session_id,omitempty"`
	Model         string            `json:"model,omitempty"`
	SlashCommands []string          `json:"slash_commands,omitempty"`
	Skills        []string          `json:"skills,omitempty"`
	MCPServers    []MCPServerStatus `json:"mcp_servers,omitempty"`
	MCPProcID     string            `json:"mcp_proc_id,omitempty"`
	HasMCPServers bool              `json:"has_mcp_servers,omitempty"`

	// ThinkingDelta / TextDelta / UserInjected / Error
	Text              string              `json:"text,omitempty"`
	Attachments       []ContextAttachment `json:"attachments,omitempty"`
	Err               string              `json:"err,omitempty"`
	injectedPromptIDs []string            // optional QueuedPrompt IDs acknowledged by EventUserInjected
	// Local stream reconciliation. The UI persists only the final block text.
	textBlock    int
	textSnapshot string

	// ToolStart / ToolDone
	blocked           *CommandContext
	toolKind          string
	toolOutcome       string // explicit cancellation or a tool left unfinished by ACP
	outputSet         bool   // provider supplied an output snapshot, including an empty one
	permissionHandled bool   // the provider already sent a permission request
	ToolCallID        string `json:"tool_call_id,omitempty"`
	ToolName          string `json:"tool_name,omitempty"`
	DisplayVerb       string `json:"display_verb,omitempty"`
	Target            string `json:"target,omitempty"`
	InputJSON         string `json:"input_json,omitempty"`
	Output            string `json:"output,omitempty"`
	ReadOnly          bool   `json:"read_only,omitempty"`
	IsError           bool   `json:"is_error,omitempty"`
	DurationMs        int64  `json:"duration_ms,omitempty"`
	FilePath          string `json:"file_path,omitempty"`
	AddedLines        int    `json:"added_lines,omitempty"`
	DeletedLines      int    `json:"deleted_lines,omitempty"`

	// PlanUpdate / PlanProposal
	PlanSteps       []PlanStep       `json:"plan_steps,omitempty"`
	PlanIntro       string           `json:"plan_intro,omitempty"`
	PlanProposal    *PlanProposal    `json:"plan_proposal,omitempty"`
	Subagent        *SubagentRun     `json:"subagent,omitempty"`
	BackgroundTasks []BackgroundTask `json:"-"`

	// Usage & Context Window
	InputTokens     int     `json:"input_tokens,omitempty"`
	OutputTokens    int     `json:"output_tokens,omitempty"`
	ContextUsed     int     `json:"context_used,omitempty"`
	ContextWindow   int     `json:"context_window,omitempty"`
	WindowEstimated bool    `json:"window_estimated,omitempty"`
	CostUSD         float64 `json:"cost_usd,omitempty"`
	ManagedByCLI    bool    `json:"managed_by_cli,omitempty"`

	// Done
	StopReason string `json:"stop_reason,omitempty"`
}

// TurnRequest holds all inputs for executing one conversational Agent turn.
type TurnRequest struct {
	approvalBackendID  string // local provider identity for temporary command rules
	reviewSource       string // process-specific MCP identifier, including warmed ACP instances
	bindReviewSource   func(string)
	localSkills        []SlashCommand
	skillCatalog       string
	claudeAutoCompact  string
	schedulePermission SchedulePermission
	mcpAttachRoot      string                 // per-run IPC identity; independent of provider working directory
	requireMCPAttach   bool                   // route Gode MCP tools only to the engine that owns this worktree
	interactiveAt      time.Time              // reference clock for proposals in sidebar chat; zero for unattended/inline turns
	SessionID          string                 `json:"session_id"`
	TurnID             string                 `json:"turn_id"`
	CLISessionID       string                 `json:"cli_session_id,omitempty"`
	ForkCLISession     bool                   `json:"fork_cli_session,omitempty"`
	Prompt             string                 `json:"prompt"`
	Mode               AgentMode              `json:"mode"`
	Approval           ApprovalPolicy         `json:"approval"`
	Model              string                 `json:"model,omitempty"`
	Effort             string                 `json:"effort,omitempty"`       // reasoning effort ("minimal", "low", "medium", "high", "xhigh", "max")
	ServiceTier        string                 `json:"service_tier,omitempty"` // "" / "default" vs "fast" / "priority"
	PrimaryRoot        string                 `json:"primary_root"`
	WorkspaceRoots     []engine.WorkspaceRoot `json:"workspace_roots,omitempty"`
	ScopeRoot          string                 `json:"scope_root,omitempty"` // optional multi-root alias filter
	ActiveFile         string                 `json:"active_file,omitempty"`
	Attachments        []ContextAttachment    `json:"attachments,omitempty"`
	History            []Message              `json:"history,omitempty"` // prior turns for stateless API backends or cross-backend handoff
	DisableTools       bool                   `json:"disable_tools,omitempty"`
	// DrainSteer atomically pops any queued follow-up prompts submitted while
	// this turn is running so multi-step / streaming backends (Direct API,
	// Claude CLI, ACP) can inject them into the active turn at safe boundaries
	// without cancelling.
	DrainSteer   func() []QueuedPrompt `json:"-"`
	steerNotify  <-chan struct{}       // signaled non-blockingly when a follow-up is queued
	requeueSteer func([]QueuedPrompt)  // restores un-delivered prompts to the front of the queue on fallback
}

// Only interactive Agent turns can delegate. Utility prompts, scheduled
// tasks and subagents never receive the parent's delegation capability.
func (req TurnRequest) canDelegate() bool {
	return req.Mode == ModeAgent && !req.DisableTools && !req.interactiveAt.IsZero() && req.schedulePermission == ""
}

// Backend executes one streaming AI turn and emits unified Events.
type Backend interface {
	ID() string
	Name() string
	Kind() BackendKind
	Capabilities() BackendCapabilities
	RunTurn(ctx context.Context, req TurnRequest, emit func(Event)) error
}

// CLIStatus summarizes local detection of an external coding CLI binary.
type CLIStatus struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ToolCallBlock represents one tool invocation stored inside an assistant message.
type ToolCallBlock struct {
	// Only live turns may offer recovery. Restored logs stay read-only.
	BlockedCommand *CommandContext `json:"-"`
	LiveOutput     string          `json:"-"` // latest provider snapshot, never a launch acknowledgement

	ID               string `json:"id"`
	Name             string `json:"name"`
	ToolKind         string `json:"tool_kind,omitempty"` // ACP may supply a human title instead of a tool name
	DisplayVerb      string `json:"display_verb"`
	Target           string `json:"target,omitempty"`
	InputJSON        string `json:"input_json,omitempty"`
	Output           string `json:"output,omitempty"`
	ReadOnly         bool   `json:"read_only,omitempty"`
	Running          bool   `json:"running,omitempty"`
	Outcome          string `json:"outcome,omitempty"` // terminal tool result, absent in legacy histories
	BackgroundStatus string `json:"background_status,omitempty"`
	IsError          bool   `json:"is_error,omitempty"`
	DurationMs       int64  `json:"duration_ms,omitempty"`
	FilePath         string `json:"file_path,omitempty"`
	AddedLines       int    `json:"added_lines,omitempty"`
	DeletedLines     int    `json:"deleted_lines,omitempty"`
}

// ContentBlock represents one ordered segment of an assistant turn (thinking,
// tool call, or Markdown prose) so UI renders interleaved steps faithfully.
type ContentBlock struct {
	textBlock int            // turn-local, never serialized
	StartedAt time.Time      `json:"-"`    // measure active work only, never restart timers on history
	Type      string         `json:"type"` // "thinking", "tool", "text"
	Text      string         `json:"text,omitempty"`
	Duration  int64          `json:"duration_ms,omitempty"` // for thinking block
	Tool      *ToolCallBlock `json:"tool,omitempty"`
}

// Message is one user or assistant message in a persisted AI conversation.
type Message struct {
	RecoveryReason   string              `json:"recovery_reason,omitempty"`
	ID               string              `json:"id"`
	Role             string              `json:"role"` // "user" or "assistant"
	Text             string              `json:"text,omitempty"`
	Attachments      []ContextAttachment `json:"attachments,omitempty"`
	CheckpointID     string              `json:"checkpoint_id,omitempty"` // user message pre-turn checkpoint for "↺ 回到此处"
	Blocks           []ContentBlock      `json:"blocks,omitempty"`        // ordered assistant blocks
	PlanSteps        []PlanStep          `json:"plan_steps,omitempty"`
	PlanIntro        string              `json:"plan_intro,omitempty"`
	Subagents        []SubagentRun       `json:"subagents,omitempty"`
	BackgroundTasks  []BackgroundTask    `json:"-"`
	Error            string              `json:"error,omitempty"`
	Done             bool                `json:"done,omitempty"`
	CreatedAt        time.Time           `json:"created_at"`
	ScheduleProposal *ScheduleProposal   `json:"schedule_proposal,omitempty"`
	PlanProposal     *PlanProposal       `json:"plan_proposal,omitempty"`
}
