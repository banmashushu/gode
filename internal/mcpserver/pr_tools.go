package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/git"
	"gode/internal/pr"
)

func resolvePRProviderAndRepo(
	ctx context.Context,
	svc engine.Service,
	rootSelector string,
	overrideProv pr.Provider,
	overrideRef *pr.RepoRef,
) (pr.Provider, pr.RepoRef, error) {
	cfg := config.Load(config.DefaultPath())
	prov := overrideProv
	if prov == nil {
		hosts := make([]pr.HostAuthConfig, 0, len(cfg.GitPRHosts))
		for _, h := range cfg.GitPRHosts {
			hosts = append(hosts, pr.HostAuthConfig{
				Provider:    h.Provider,
				Host:        h.Host,
				OwnerFilter: h.OwnerFilter,
				APIBaseURL:  h.APIBaseURL,
				TokenRef:    h.TokenRef,
			})
		}
		prov = pr.NewGitHubProvider(pr.NewAuthResolver(hosts))
	}
	if overrideRef != nil {
		return prov, *overrideRef, nil
	}
	wsRoot, err := matchWorkspaceRoot(ctx, svc, rootSelector)
	if err != nil {
		return nil, pr.RepoRef{}, err
	}
	repo := git.NewRepo(wsRoot.Dir)
	ri, err := repo.PrimaryRemoteInfo(ctx)
	if err != nil {
		return nil, pr.RepoRef{}, err
	}
	if ri.Provider == "" || ri.Provider == "unknown" {
		if matched, ok := cfg.MatchPRHost(ri.Host, ri.HostAlias, ri.Owner); ok {
			if matched.Provider != "" {
				ri.Provider = matched.Provider
			} else {
				ri.Provider = "github"
			}
		}
	}
	if ri.Provider != "github" {
		return nil, pr.RepoRef{}, fmt.Errorf("unsupported PR hosting provider %q (%s)", ri.Provider, ri.Host)
	}
	return prov, pr.RepoRef{
		Provider:  ri.Provider,
		Host:      ri.Host,
		HostAlias: ri.HostAlias,
		Owner:     ri.Owner,
		Repo:      ri.Repo,
		Remote:    ri.Name,
	}, nil
}

// addAlwaysConfirmPRTool registers a Pull Request write MCP tool that ALWAYS
// requires explicit human approval via Passenger's permission dialog (risk="pr_review"),
// even for built-in Gode AI sidebar callers or when MCP mode is Auto.
func addAlwaysConfirmPRTool[In any](
	srv *mcp.Server,
	svc engine.Service,
	tool *mcp.Tool,
	validate func(args In) error,
	fn func(ctx context.Context, args In) (*mcp.CallToolResult, error),
) {
	ensureToolDeferredMeta(tool)
	source, _ := serviceCallPolicy(svc)
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		argsBytes, _ := json.Marshal(args)
		argsStr := string(argsBytes)
		if argsStr == "null" || argsStr == "{}" {
			argsStr = ""
		}

		if validate != nil {
			if err := validate(args); err != nil {
				_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
					Tool:       tool.Name,
					Args:       argsStr,
					Status:     "error",
					DurationMs: time.Since(start).Milliseconds(),
					Source:     source,
					Error:      err.Error(),
				})
				return errResult(err), nil, nil
			}
		}

		if err := svc.RequestMCPPermission(ctx, tool.Name, "pr_review", argsStr); err != nil {
			status := "error"
			if strings.Contains(err.Error(), "denied") {
				status = "denied"
			}
			_ = svc.RecordMCPCall(context.Background(), engine.MCPCallRecord{
				Tool:       tool.Name,
				Args:       argsStr,
				Status:     status,
				DurationMs: time.Since(start).Milliseconds(),
				Source:     source,
				Error:      err.Error(),
			})
			return errResult(err), nil, nil
		}

		res, err := fn(ctx, args)
		rec := engine.MCPCallRecord{
			Tool:       tool.Name,
			Args:       argsStr,
			Status:     "ok",
			DurationMs: time.Since(start).Milliseconds(),
			Source:     source,
		}
		if err != nil {
			rec.Status = "error"
			rec.Error = err.Error()
			_ = svc.RecordMCPCall(context.Background(), rec)
			return errResult(err), nil, nil
		}
		if res != nil && res.IsError {
			rec.Status = "error"
		}
		_ = svc.RecordMCPCall(context.Background(), rec)
		return res, nil, nil
	})
}

func registerPRTools(srv *mcp.Server, svc engine.Service, overrideProv pr.Provider, overrideRef *pr.RepoRef) {
	type listPRArgs struct {
		State string `json:"state,omitempty" jsonschema:"Filter state: open (default), merged, closed, or all"`
		Query string `json:"query,omitempty" jsonschema:"Optional search text filter"`
		Limit int    `json:"limit,omitempty" jsonschema:"Maximum number of PRs to return (default 20)"`
		Root  string `json:"root,omitempty" jsonschema:"Optional workspace root name or directory path"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "pr_list",
		Description: "List Pull Requests for the active GitHub repository (read-only).",
	}, "", func(ctx context.Context, args listPRArgs) (*mcp.CallToolResult, error) {
		prov, ref, err := resolvePRProviderAndRepo(ctx, svc, args.Root, overrideProv, overrideRef)
		if err != nil {
			return nil, err
		}
		st := pr.FilterState(strings.ToLower(strings.TrimSpace(args.State)))
		if st == "" {
			st = pr.FilterOpen
		}
		lim := args.Limit
		if lim <= 0 {
			lim = 20
		}
		items, err := prov.ListPRs(ctx, ref, pr.ListOptions{State: st, Query: args.Query, Limit: lim})
		if err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{"repo": ref.Owner + "/" + ref.Repo, "pull_requests": items}), nil
	})

	type getPRArgs struct {
		PRNumber int    `json:"pr_number" jsonschema:"Pull Request number"`
		Root     string `json:"root,omitempty" jsonschema:"Optional workspace root name or directory path"`
	}
	addGuardedTool(srv, svc, &mcp.Tool{
		Name:        "pr_get",
		Description: "Fetch full Pull Request details including metadata, changed files, review threads, and CI checks (read-only).",
	}, "", func(ctx context.Context, args getPRArgs) (*mcp.CallToolResult, error) {
		if args.PRNumber <= 0 {
			return nil, fmt.Errorf("pr_number must be positive")
		}
		prov, ref, err := resolvePRProviderAndRepo(ctx, svc, args.Root, overrideProv, overrideRef)
		if err != nil {
			return nil, err
		}
		det, err := prov.GetPRDetail(ctx, ref, args.PRNumber)
		if err != nil {
			return nil, err
		}
		return jsonResult(det), nil
	})

	type addCommentArgs struct {
		PRNumber int    `json:"pr_number" jsonschema:"Pull Request number"`
		Body     string `json:"body" jsonschema:"Markdown comment body to post on the Pull Request"`
		Root     string `json:"root,omitempty" jsonschema:"Optional workspace root name or directory path"`
	}
	addAlwaysConfirmPRTool(srv, svc, &mcp.Tool{
		Name:        "pr_add_comment",
		Description: "Post a general conversation comment on a GitHub Pull Request. ALWAYS requires explicit user confirmation before posting.",
	}, func(args addCommentArgs) error {
		if args.PRNumber <= 0 || strings.TrimSpace(args.Body) == "" {
			return fmt.Errorf("pr_number and non-empty body are required")
		}
		return nil
	}, func(ctx context.Context, args addCommentArgs) (*mcp.CallToolResult, error) {
		prov, ref, err := resolvePRProviderAndRepo(ctx, svc, args.Root, overrideProv, overrideRef)
		if err != nil {
			return nil, err
		}
		cm, err := prov.AddComment(ctx, ref, args.PRNumber, "", strings.TrimSpace(args.Body))
		if err != nil {
			return nil, err
		}
		return jsonResult(cm), nil
	})

	type addInlineArgs struct {
		PRNumber  int    `json:"pr_number" jsonschema:"Pull Request number"`
		Path      string `json:"path" jsonschema:"Repository-relative file path"`
		Line      int    `json:"line" jsonschema:"1-based line number in the diff"`
		Side      string `json:"side,omitempty" jsonschema:"Diff side: RIGHT (default) or LEFT"`
		Body      string `json:"body" jsonschema:"Inline review comment Markdown (supports GitHub suggestion code fences)"`
		AsPending *bool  `json:"as_pending,omitempty" jsonschema:"When true (default), saves as a private Pending review draft instead of publishing immediately"`
		Root      string `json:"root,omitempty" jsonschema:"Optional workspace root name or directory path"`
	}
	addAlwaysConfirmPRTool(srv, svc, &mcp.Tool{
		Name:        "pr_add_inline_comment",
		Description: "Add an inline diff review comment (defaulting to a Pending draft) on a GitHub Pull Request. ALWAYS requires explicit user confirmation.",
	}, func(args addInlineArgs) error {
		if args.PRNumber <= 0 || strings.TrimSpace(args.Path) == "" || args.Line <= 0 || strings.TrimSpace(args.Body) == "" {
			return fmt.Errorf("pr_number, path, positive line, and non-empty body are required")
		}
		return nil
	}, func(ctx context.Context, args addInlineArgs) (*mcp.CallToolResult, error) {
		prov, ref, err := resolvePRProviderAndRepo(ctx, svc, args.Root, overrideProv, overrideRef)
		if err != nil {
			return nil, err
		}
		det, err := prov.GetPRDetail(ctx, ref, args.PRNumber)
		if err != nil {
			return nil, err
		}
		asPending := true
		if args.AsPending != nil {
			asPending = *args.AsPending
		}
		side := strings.ToUpper(strings.TrimSpace(args.Side))
		if side != "LEFT" {
			side = "RIGHT"
		}
		th, err := prov.AddInlineComment(ctx, ref, pr.AddInlineCommentParams{
			PRNumber:        args.PRNumber,
			PRNodeID:        det.PR.ID,
			PendingReviewID: det.PendingReviewID,
			CommitSHA:       det.PR.HeadSHA,
			Path:            strings.TrimSpace(args.Path),
			Line:            args.Line,
			Side:            side,
			Body:            strings.TrimSpace(args.Body),
			AsPending:       asPending,
		})
		if err != nil {
			return nil, err
		}
		return jsonResult(th), nil
	})

	type submitReviewArgs struct {
		PRNumber int    `json:"pr_number" jsonschema:"Pull Request number"`
		Event    string `json:"event" jsonschema:"Review verdict: APPROVE, REQUEST_CHANGES, or COMMENT"`
		Body     string `json:"body,omitempty" jsonschema:"Optional review summary Markdown"`
		Root     string `json:"root,omitempty" jsonschema:"Optional workspace root name or directory path"`
	}
	addAlwaysConfirmPRTool(srv, svc, &mcp.Tool{
		Name:        "pr_submit_review",
		Description: "Submit a GitHub Pull Request review (APPROVE, REQUEST_CHANGES, or COMMENT, including any existing pending inline drafts). ALWAYS requires explicit user confirmation.",
	}, func(args submitReviewArgs) error {
		if args.PRNumber <= 0 {
			return fmt.Errorf("pr_number must be positive")
		}
		switch strings.ToUpper(strings.TrimSpace(args.Event)) {
		case pr.ReviewEventApprove, pr.ReviewEventRequestChanges, pr.ReviewEventComment:
			return nil
		default:
			return fmt.Errorf("event must be APPROVE, REQUEST_CHANGES, or COMMENT")
		}
	}, func(ctx context.Context, args submitReviewArgs) (*mcp.CallToolResult, error) {
		ev := strings.ToUpper(strings.TrimSpace(args.Event))
		prov, ref, err := resolvePRProviderAndRepo(ctx, svc, args.Root, overrideProv, overrideRef)
		if err != nil {
			return nil, err
		}
		det, err := prov.GetPRDetail(ctx, ref, args.PRNumber)
		if err != nil {
			return nil, err
		}
		if err := prov.SubmitReview(ctx, ref, pr.SubmitReviewParams{
			PRNumber:        args.PRNumber,
			PRNodeID:        det.PR.ID,
			PendingReviewID: det.PendingReviewID,
			CommitSHA:       det.PR.HeadSHA,
			Event:           ev,
			Body:            strings.TrimSpace(args.Body),
		}); err != nil {
			return nil, err
		}
		return jsonResult(map[string]any{"pr_number": args.PRNumber, "event": ev, "submitted": true}), nil
	})
}
