package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

func (r TurnRequest) claudeInteractivePermissions() bool {
	return !r.DisableTools && r.schedulePermission == "" && r.Mode != ModePlan && r.Mode != ModeAsk &&
		r.Approval != ApprovalReadOnly && r.Approval != ApprovalBypass
}

type claudeControl struct {
	Type    string `json:"type"`
	ID      string `json:"request_id"`
	Request struct {
		Subtype string          `json:"subtype"`
		Name    string          `json:"tool_name"`
		Input   json.RawMessage `json:"input"`
		ToolID  string          `json:"tool_use_id"`
	} `json:"request"`
}

type claudePermissionAnswer struct {
	id     string
	line   string
	denied bool
}

// All maps and writes belong to the stream reader. Waiting in a separate
// goroutine lets the CLI withdraw a request or finish the turn at any time.
type claudePermissions struct {
	ctx      context.Context
	req      TurnRequest
	broker   *ApprovalBroker
	requests map[string]context.CancelFunc
	seen     map[string]bool
	answers  chan claudePermissionAnswer
	denied   bool
}

func (p *claudePermissions) cancelAll() {
	for _, cancel := range p.requests {
		if cancel != nil {
			cancel()
		}
	}
}

// Report only fresh permission requests that can pause a live response.
func (p *claudePermissions) control(line string) bool {
	var msg claudeControl
	if json.Unmarshal([]byte(line), &msg) != nil || msg.ID == "" {
		return false
	}
	cancel, seen := p.requests[msg.ID]
	if msg.Type == "control_cancel_request" {
		p.denied = true
		if cancel != nil {
			cancel()
		}
		p.requests[msg.ID] = nil
		return false
	}
	if seen {
		return false
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.requests[msg.ID] = cancel
	r := msg.Request
	if r.ToolID != "" {
		p.seen[r.ToolID] = true
	}
	valid := r.Subtype == "can_use_tool" && r.Name != "" && r.ToolID != "" && len(r.Input) > 0 && r.Input[0] == '{'
	go func() {
		denied := true
		response := map[string]any{"request_id": msg.ID, "subtype": "error", "error": "Unsupported Claude Code control request"}
		if valid {
			decision := map[string]any{"toolUseID": r.ToolID, "behavior": "deny", "message": "Permission denied. Stop and wait for new instructions."}
			if p.broker != nil && p.req.claudeInteractivePermissions() {
				pending := p.req.nativeApproval("Claude Code", r.Name, "", string(r.Input), "")
				if err := p.broker.Request(ctx, pending); err == nil {
					denied = false
					// Return the exact requested input, with no rule updates.
					decision = map[string]any{"toolUseID": r.ToolID, "behavior": "allow", "updatedInput": r.Input}
				}
			}
			response = map[string]any{"request_id": msg.ID, "subtype": "success", "response": decision}
		}
		buf, _ := json.Marshal(map[string]any{"type": "control_response", "response": response})
		select {
		case p.answers <- claudePermissionAnswer{id: msg.ID, line: string(buf) + "\n", denied: denied}:
		case <-ctx.Done():
		}
	}()
	return valid
}

const claudePermissionReplyTimeout = 5 * time.Second

func (p *claudePermissions) reply(proc *claudeSessionProc, answer claudePermissionAnswer) error {
	cancel := p.requests[answer.id]
	if cancel == nil || p.ctx.Err() != nil {
		return nil
	}
	p.requests[answer.id] = nil
	p.denied = p.denied || answer.denied
	cancel()
	writeCtx := p.ctx
	if writeCtx == nil {
		writeCtx = context.Background()
	}
	writeCtx, writeCancel := context.WithTimeout(writeCtx, claudePermissionReplyTimeout)
	defer writeCancel()
	if err := proc.writeLineCtx(writeCtx, answer.line); err != nil {
		return fmt.Errorf("Claude Code permission response: %w", err)
	}
	return nil
}
