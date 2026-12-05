package tools

import (
	"encoding/json"
	"fmt"
)

// Decision describes whether a tool request may execute, must ask, or is blocked.
type Decision string

const (
	Allow Decision = "allow"
	Ask   Decision = "ask"
	Deny  Decision = "deny"
)

// PermissionRequest includes the exact invocation and the scope of any session grant.
type PermissionRequest struct {
	Tool          string   `json:"tool"`
	Action        string   `json:"action"`
	Target        string   `json:"target"`
	Directory     string   `json:"directory,omitempty"`
	Decision      Decision `json:"decision"`
	CleanDecision Decision `json:"clean_decision,omitempty"`
	Reason        string   `json:"reason"`
	Scope         string   `json:"scope,omitempty"`
	Tainted       bool     `json:"tainted"`
	grantKey      string
}

// ApprovalResponse either approves a request, rejects it, or rejects with feedback.
type ApprovalResponse struct {
	Approved       bool   `json:"approved"`
	Feedback       string `json:"feedback,omitempty"`
	BlockedByTaint bool   `json:"blocked_by_taint,omitempty"`
}

// PermissionEvent records policy decisions, prompted responses, and grant reuse.
type PermissionEvent struct {
	PermissionRequest
	ApprovalResponse
	Remembered bool `json:"remembered,omitempty"`
}

// authorize evaluates a session grant only after the caller has applied mandatory rules.
func (s *Session) authorize(req PermissionRequest) (bool, string) {
	req.Tainted = s.Tainted
	event := PermissionEvent{PermissionRequest: req}

	switch req.Decision {
	case Allow:
		event.Approved = true
	case Ask:
		if req.grantKey != "" && !s.Tainted && !s.DisableGrants && s.grants[req.grantKey] {
			event.Approved = true
			event.Remembered = true
		} else {
			if s.Prompt != nil {
				event.ApprovalResponse = s.Prompt(req)
			} else if s.Approve != nil && req.Tool != "run_command" {
				event.Approved = s.Approve(req.Action, req.Target, s.Tainted)
			}

			// Feedback always rejects, even if a caller also sets Approved.
			if event.Feedback != "" {
				event.Approved = false
			}

			if s.OnApproval != nil {
				s.OnApproval(req.Action, req.Target, s.Tainted, event.Approved)
			}

			if event.Approved && req.grantKey != "" && !s.Tainted && !s.DisableGrants {
				if s.grants == nil {
					s.grants = make(map[string]bool)
				}

				s.grants[req.grantKey] = true
			}
		}
	}

	if s.OnPermission != nil {
		s.OnPermission(event)
	}

	if event.Approved {
		return true, ""
	}

	if event.Feedback != "" {
		feedback, _ := json.Marshal(event.Feedback)

		return false, fmt.Sprintf("error: action denied; not executed. Feedback: %s", feedback)
	}

	if req.Decision == Deny {
		return false, "error: action denied by policy: " + req.Reason
	}

	if req.Reason != "" {
		return false, "error: action denied: " + req.Reason
	}

	return false, "error: action denied by user"
}

// ClearGrants expires in-memory approvals when starting or loading a thread.
func (s *Session) ClearGrants() {
	s.grants = nil
}
