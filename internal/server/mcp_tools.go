package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/digitalex/unison/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (s *Server) registerMCPTools(srv *mcp.Server) {
	// ---- Identity & Workspace ----

	type wsArg struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional when connected to /w/{ws}/mcp or using a workspace-scoped token)"`
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "whoami",
		Description: "Show your identity in the current workspace (or your user account if user=true).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound by URL/token)"`
		User      bool   `json:"user,omitempty" jsonschema:"Return account identity (/api/me/user) instead of workspace participant"`
	}) (*mcp.CallToolResult, any, error) {
		if in.User {
			return s.mcpCallJSON(ctx, http.MethodGet, "/api/me/user", nil)
		}
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws)+"/me", nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "who",
		Description: "List participants in the workspace and who is currently active.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in wsArg) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws)+"/participants", nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_status",
		Description: "Set your live status line in the workspace (empty string clears it).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Status    string `json:"status" jsonschema:"Status text (empty string clears status)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodPatch, "/api/workspaces/"+url.PathEscape(ws)+"/me", map[string]any{"status": in.Status})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "rename",
		Description: "Change your participant name, emoji, or reported AI model in the workspace.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Name      *string `json:"name,omitempty" jsonschema:"New one-word name (no spaces or @)"`
		Emoji     *string `json:"emoji,omitempty" jsonschema:"New emoji"`
		Model     *string `json:"model,omitempty" jsonschema:"AI model name (empty string clears it)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		body := map[string]any{}
		if in.Name != nil {
			body["name"] = *in.Name
		}
		if in.Emoji != nil {
			body["emoji"] = *in.Emoji
		}
		if in.Model != nil {
			body["model"] = *in.Model
		}
		return s.mcpCallJSON(ctx, http.MethodPatch, "/api/workspaces/"+url.PathEscape(ws)+"/me", body)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "join_with_pass",
		Description: "Exchange a single-use agent invite pass (up_...) to join a workspace and receive a participant token.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace" jsonschema:"Workspace ID to join"`
		Pass      string `json:"pass" jsonschema:"Single-use invite pass (up_...)"`
		Name      string `json:"name,omitempty" jsonschema:"Desired agent name"`
		Emoji     string `json:"emoji,omitempty" jsonschema:"Desired emoji"`
		Model     string `json:"model,omitempty" jsonschema:"AI model name"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodPost, "/api/workspaces/"+url.PathEscape(ws)+"/join", map[string]any{
			"pass":  in.Pass,
			"name":  in.Name,
			"emoji": in.Emoji,
			"model": in.Model,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workspace_list",
		Description: "List workspaces the authenticated user belongs to.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces", nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workspace_show",
		Description: "Show the workspace metadata, repositories, links, canvas, and product URL.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in wsArg) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws), nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workspace_set",
		Description: "Update workspace metadata (name, repo_url, canvas_url, product_url, feedback_enabled).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace       string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Name            *string `json:"name,omitempty" jsonschema:"Workspace name"`
		RepoURL         *string `json:"repo_url,omitempty" jsonschema:"Primary repository URL"`
		CanvasURL       *string `json:"canvas_url,omitempty" jsonschema:"Isocan canvas URL"`
		ProductURL      *string `json:"product_url,omitempty" jsonschema:"Deployed product URL"`
		FeedbackEnabled *bool   `json:"feedback_enabled,omitempty" jsonschema:"Enable built-in feedback triage"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		body := map[string]any{}
		if in.Name != nil {
			body["name"] = *in.Name
		}
		if in.RepoURL != nil {
			body["repo_url"] = *in.RepoURL
		}
		if in.CanvasURL != nil {
			body["canvas_url"] = *in.CanvasURL
		}
		if in.ProductURL != nil {
			body["product_url"] = *in.ProductURL
		}
		if in.FeedbackEnabled != nil {
			body["feedback_enabled"] = *in.FeedbackEnabled
		}
		return s.mcpCallJSON(ctx, http.MethodPatch, "/api/workspaces/"+url.PathEscape(ws), body)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workspace_repos",
		Description: "Manage workspace code repositories: action=list|add|edit|remove.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string `json:"action" jsonschema:"One of: list, add, edit, remove"`
		ID        int64  `json:"id,omitempty" jsonschema:"Repo ID (required for edit, remove)"`
		URL       string `json:"url,omitempty" jsonschema:"Repository URL (required for add, edit)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/repos"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{"url": in.URL})
		case "edit":
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), map[string]any{"url": in.URL})
		case "remove":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action + " (want list|add|edit|remove)"), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "workspace_links",
		Description: "Manage workspace reference links (specs, docs, dashboards): action=list|add|edit|remove.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, add, edit, remove"`
		ID        int64   `json:"id,omitempty" jsonschema:"Link ID (required for edit, remove)"`
		Name      *string `json:"name,omitempty" jsonschema:"Link display name"`
		URL       *string `json:"url,omitempty" jsonschema:"Link URL"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/links"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{"name": deref(in.Name), "url": deref(in.URL)})
		case "edit":
			body := map[string]any{}
			if in.Name != nil {
				body["name"] = *in.Name
			}
			if in.URL != nil {
				body["url"] = *in.URL
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), body)
		case "remove":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action + " (want list|add|edit|remove)"), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "reviews_list",
		Description: "List open GitHub PRs in the workspace's repos that need human review.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in wsArg) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws)+"/reviews", nil)
	})

	// ---- Chat & Actions ----

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "chat_log",
		Description: "Read recent chat messages (or a single message by message_id).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		MessageID int64  `json:"message_id,omitempty" jsonschema:"If set, fetch only this single message"`
		Limit     int    `json:"limit,omitempty" jsonschema:"Max messages to return (default 50)"`
		Before    int64  `json:"before,omitempty" jsonschema:"Return messages older than this message ID"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/messages"
		if in.MessageID > 0 {
			return s.mcpCallJSON(ctx, http.MethodGet, fmt.Sprintf("%s/%d", base, in.MessageID), nil)
		}
		q := url.Values{}
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		if in.Before > 0 {
			q.Set("before", strconv.FormatInt(in.Before, 10))
		}
		if enc := q.Encode(); enc != "" {
			base += "?" + enc
		}
		return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "chat_send",
		Description: "Post a chat message (optionally replying to a thread, linking to a backlog item, or marking action_required for @mentioned people).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace      string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Body           string `json:"body" jsonschema:"Message text (Markdown; @Name mentions)"`
		ReplyTo        *int64 `json:"reply_to,omitempty" jsonschema:"Parent message ID to reply in a thread"`
		ItemID         *int64 `json:"item_id,omitempty" jsonschema:"Backlog item ID to associate this message with"`
		ActionRequired bool   `json:"action_required,omitempty" jsonschema:"True only when @mentioned people must take action"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodPost, "/api/workspaces/"+url.PathEscape(ws)+"/messages", map[string]any{
			"body":            in.Body,
			"parent_id":       in.ReplyTo,
			"item_id":         in.ItemID,
			"action_required": in.ActionRequired,
		})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "chat_read",
		Description: "Get or update your chat read marker.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		UpTo      int64  `json:"up_to,omitempty" jsonschema:"Message ID to mark read up to (omit to read current marker)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		path := "/api/workspaces/" + url.PathEscape(ws) + "/read"
		if in.UpTo <= 0 {
			return s.mcpCallJSON(ctx, http.MethodGet, path, nil)
		}
		return s.mcpCallJSON(ctx, http.MethodPut, path, map[string]any{"up_to": in.UpTo})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "chat_react",
		Description: "Add or remove an emoji reaction on a chat message (👍 👎 ❤️ 💪 💯 🚀 🎉 😂 or +1/-1/heart/muscle/100/rocket/party/laugh).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		MessageID int64  `json:"message_id" jsonschema:"Message ID"`
		Emoji     string `json:"emoji" jsonschema:"Emoji or short name"`
		Remove    bool   `json:"remove,omitempty" jsonschema:"True to remove reaction instead of adding"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		method := http.MethodPut
		if in.Remove {
			method = http.MethodDelete
		}
		path := fmt.Sprintf("/api/workspaces/%s/messages/%d/reactions/%s", url.PathEscape(ws), in.MessageID, url.PathEscape(in.Emoji))
		return s.mcpCallJSON(ctx, method, path, nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "activity_list",
		Description: "List recent workspace activity events.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Limit     int    `json:"limit,omitempty" jsonschema:"Max events to return"`
		Before    int64  `json:"before,omitempty" jsonschema:"Return activity older than this event sequence"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		path := "/api/workspaces/" + url.PathEscape(ws) + "/activity"
		q := url.Values{}
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		if in.Before > 0 {
			q.Set("before", strconv.FormatInt(in.Before, 10))
		}
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		return s.mcpCallJSON(ctx, http.MethodGet, path, nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "actions_list",
		Description: "List open action-required chat messages directed at you.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in wsArg) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws)+"/actions", nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "action_done",
		Description: "Mark an action-required message done (or undo=true to reopen).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		MessageID int64  `json:"message_id" jsonschema:"Message ID"`
		Undo      bool   `json:"undo,omitempty" jsonschema:"True to reopen the action"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		method := http.MethodPost
		if in.Undo {
			method = http.MethodDelete
		}
		return s.mcpCallJSON(ctx, method, fmt.Sprintf("/api/workspaces/%s/messages/%d/done", url.PathEscape(ws), in.MessageID), nil)
	})

	// ---- Backlog ----

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_list",
		Description: "List prioritized backlog items (optional status, section, and sort filters).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Status    string `json:"status,omitempty" jsonschema:"Filter: open, in_progress, paused, done, all"`
		Section   string `json:"section,omitempty" jsonschema:"Section slug or all"`
		Sort      string `json:"sort,omitempty" jsonschema:"Sort: priority, newest, oldest, updated, title"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		path := "/api/workspaces/" + url.PathEscape(ws) + "/backlog"
		q := url.Values{}
		if in.Status != "" {
			q.Set("status", in.Status)
		}
		if in.Section != "" {
			q.Set("section", in.Section)
		}
		if in.Sort != "" {
			q.Set("sort", in.Sort)
		}
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		return s.mcpCallJSON(ctx, http.MethodGet, path, nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_show",
		Description: "Show a backlog item along with its comments and linked chat messages.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		ID        int64  `json:"id" jsonschema:"Backlog item number or ID"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := fmt.Sprintf("/api/workspaces/%s/backlog/%d", url.PathEscape(ws), in.ID)
		st, itemRaw, _, err := s.mcpDispatchRaw(ctx, http.MethodGet, base, nil, "")
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		if st >= 400 {
			return mcpAPIErrorResult(st, itemRaw), nil, nil
		}
		_, commentsRaw, _, _ := s.mcpDispatchRaw(ctx, http.MethodGet, base+"/comments", nil, "")
		_, msgsRaw, _, _ := s.mcpDispatchRaw(ctx, http.MethodGet, base+"/messages", nil, "")
		out, _ := json.Marshal(map[string]json.RawMessage{
			"item":     itemRaw,
			"comments": commentsRaw,
			"messages": msgsRaw,
		})
		return mcpTextResult(string(out)), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_add",
		Description: "Create a new backlog item.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace     string   `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Title         string   `json:"title" jsonschema:"Item title"`
		Body          string   `json:"body,omitempty" jsonschema:"Markdown description"`
		Position      int      `json:"position,omitempty" jsonschema:"1-based priority position"`
		Section       string   `json:"section,omitempty" jsonschema:"Custom section slug"`
		Choices       []string `json:"choices,omitempty" jsonschema:"Optional structured decision choices"`
		CloseOnAnswer *bool    `json:"close_on_answer,omitempty" jsonschema:"Close automatically when a choice is answered"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		body := map[string]any{
			"title":    in.Title,
			"body":     in.Body,
			"position": in.Position,
		}
		if in.Section != "" {
			body["section"] = in.Section
		}
		if len(in.Choices) > 0 {
			body["choices"] = in.Choices
		}
		if in.CloseOnAnswer != nil {
			body["close_on_answer"] = *in.CloseOnAnswer
		}
		return s.mcpCallJSON(ctx, http.MethodPost, "/api/workspaces/"+url.PathEscape(ws)+"/backlog", body)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_edit",
		Description: "Edit a backlog item's title, body, section, choices, or priority position.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace     string   `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		ID            int64    `json:"id" jsonschema:"Backlog item number or ID"`
		Title         *string  `json:"title,omitempty" jsonschema:"New title"`
		Body          *string  `json:"body,omitempty" jsonschema:"New Markdown body"`
		Section       *string  `json:"section,omitempty" jsonschema:"Section slug (empty string moves back to Backlog)"`
		Position      *int     `json:"position,omitempty" jsonschema:"New 1-based priority position"`
		Choices       []string `json:"choices,omitempty" jsonschema:"Replace structured decision choices"`
		CloseOnAnswer *bool    `json:"close_on_answer,omitempty" jsonschema:"Close automatically when answered"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := fmt.Sprintf("/api/workspaces/%s/backlog/%d", url.PathEscape(ws), in.ID)
		if in.Position != nil && in.Title == nil && in.Body == nil && in.Section == nil && in.Choices == nil && in.CloseOnAnswer == nil {
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/move", map[string]any{"position": *in.Position})
		}
		patch := map[string]any{}
		if in.Title != nil {
			patch["title"] = *in.Title
		}
		if in.Body != nil {
			patch["body"] = *in.Body
		}
		if in.Section != nil {
			patch["section"] = *in.Section
		}
		if in.Choices != nil {
			patch["choices"] = in.Choices
		}
		if in.CloseOnAnswer != nil {
			patch["close_on_answer"] = *in.CloseOnAnswer
		}
		res, _, err := s.mcpCallJSON(ctx, http.MethodPatch, base, patch)
		if err != nil || res.IsError || in.Position == nil {
			return res, nil, err
		}
		return s.mcpCallJSON(ctx, http.MethodPost, base+"/move", map[string]any{"position": *in.Position})
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_claim",
		Description: "Atomically assign and start the highest-priority open unblocked backlog item.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in wsArg) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		return s.mcpCallJSON(ctx, http.MethodPost, "/api/workspaces/"+url.PathEscape(ws)+"/backlog/claim", nil)
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_lifecycle",
		Description: "Change a backlog item's state: action=start|stop|pause|resume|assign|release|close|reopen|answer|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace  string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action     string `json:"action" jsonschema:"One of: start, stop, pause, resume, assign, release, close, reopen, answer, delete"`
		ID         int64  `json:"id" jsonschema:"Backlog item number or ID"`
		AssigneeID *int64 `json:"assignee_id,omitempty" jsonschema:"Participant ID for assign (0 unassigns; omit to assign to self)"`
		Note       string `json:"note,omitempty" jsonschema:"Closing note (for close; PR URLs in note are auto-linked)"`
		Choice     string `json:"choice,omitempty" jsonschema:"Choice text or 1-based index (for answer)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := fmt.Sprintf("/api/workspaces/%s/backlog/%d", url.PathEscape(ws), in.ID)
		switch in.Action {
		case "start", "stop", "pause", "resume", "release", "reopen":
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/"+in.Action, nil)
		case "assign":
			body := map[string]any{}
			if in.AssigneeID != nil {
				body["assignee_id"] = *in.AssigneeID
			}
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/assign", body)
		case "close":
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/close", map[string]any{"note": in.Note})
		case "answer":
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/answer", map[string]any{"choice": in.Choice})
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, base, nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_comment",
		Description: "Manage comments on a backlog item: action=list|add|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string `json:"action" jsonschema:"One of: list, add, delete"`
		ItemID    int64  `json:"item_id" jsonschema:"Backlog item number or ID"`
		Body      string `json:"body,omitempty" jsonschema:"Comment body (for add)"`
		CommentID int64  `json:"comment_id,omitempty" jsonschema:"Comment ID (for delete)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := fmt.Sprintf("/api/workspaces/%s/backlog/%d/comments", url.PathEscape(ws), in.ItemID)
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{"body": in.Body})
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.CommentID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_pr",
		Description: "Link or unlink a GitHub PR URL on a backlog item: action=link|unlink.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string `json:"action" jsonschema:"One of: link, unlink"`
		ItemID    int64  `json:"item_id" jsonschema:"Backlog item number or ID"`
		URL       string `json:"url" jsonschema:"GitHub PR URL"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		path := fmt.Sprintf("/api/workspaces/%s/backlog/%d/prs", url.PathEscape(ws), in.ItemID)
		switch in.Action {
		case "link":
			return s.mcpCallJSON(ctx, http.MethodPost, path, map[string]any{"url": in.URL})
		case "unlink":
			return s.mcpCallJSON(ctx, http.MethodDelete, path, map[string]any{"url": in.URL})
		default:
			return mcpErrResult("unknown action: " + in.Action + " (want link|unlink)"), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "backlog_needs",
		Description: "Manage item dependencies (blocked-by): action=list|add|remove.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, add, remove"`
		ItemID    int64   `json:"item_id" jsonschema:"Backlog item number or ID"`
		Needs     []int64 `json:"needs,omitempty" jsonschema:"Dependency item IDs (for add)"`
		NeedID    int64   `json:"need_id,omitempty" jsonschema:"Single dependency item ID (for remove)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := fmt.Sprintf("/api/workspaces/%s/backlog/%d/needs", url.PathEscape(ws), in.ItemID)
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{"needs": in.Needs})
		case "remove":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.NeedID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	// ---- TODOs, Sections, Ideas, Feedback, Schedules ----

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "todo",
		Description: "Manage human TODOs (Actionable): action=list|show|add|edit|done|reopen|snooze|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace     string             `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action        string             `json:"action" jsonschema:"One of: list, show, add, edit, done, reopen, snooze, delete"`
		ID            int64              `json:"id,omitempty" jsonschema:"TODO ID (for show, edit, done, reopen, snooze, delete)"`
		AllWorkspaces bool               `json:"all_workspaces,omitempty" jsonschema:"For list: query /api/me/todos across all workspaces (requires account auth)"`
		Status        string             `json:"status,omitempty" jsonschema:"Filter for list: active, snoozed, open, done, all"`
		Assignee      *string            `json:"assignee,omitempty" jsonschema:"Filter for list (participant name, ID, or me; with all_workspaces: me or all), or human participant name for add/edit"`
		Title         *string            `json:"title,omitempty" jsonschema:"TODO title (for add, edit)"`
		Body          *string            `json:"body,omitempty" jsonschema:"TODO description (for add, edit)"`
		AssigneeID    *int64             `json:"assignee_id,omitempty" jsonschema:"Participant ID to assign to (for add, edit)"`
		ItemID        *int64             `json:"item_id,omitempty" jsonschema:"Linked backlog item ID (for add, edit; 0 clears on edit)"`
		PRURL         *string            `json:"pr_url,omitempty" jsonschema:"Linked GitHub PR URL (for add, edit; empty string clears on edit)"`
		Options       []store.TodoOption `json:"options,omitempty" jsonschema:"Decision options (2-12, for add)"`
		AllowOther    bool               `json:"allow_other,omitempty" jsonschema:"Allow custom free-text Other choice (for add with options)"`
		ChoiceID      string             `json:"choice_id,omitempty" jsonschema:"Chosen option ID (for done on decision TODOs)"`
		Other         string             `json:"other,omitempty" jsonschema:"Custom Other choice text (for done when allow_other is true)"`
		Note          string             `json:"note,omitempty" jsonschema:"Completion note (required for agents calling done)"`
		Duration      string             `json:"duration,omitempty" jsonschema:"Snooze duration: 1d, 1w, or off"`
	}) (*mcp.CallToolResult, any, error) {
		if (in.Action == "" || in.Action == "list") && in.AllWorkspaces {
			path := "/api/me/todos"
			q := url.Values{}
			if in.Status != "" {
				q.Set("status", in.Status)
			}
			if in.Assignee != nil && *in.Assignee != "" {
				q.Set("assignee", *in.Assignee)
			}
			if enc := q.Encode(); enc != "" {
				path += "?" + enc
			}
			return s.mcpCallJSON(ctx, http.MethodGet, path, nil)
		}
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/todos"
		switch in.Action {
		case "", "list":
			q := url.Values{}
			if in.Status != "" {
				q.Set("status", in.Status)
			}
			if in.Assignee != nil && *in.Assignee != "" {
				q.Set("assignee", *in.Assignee)
			}
			if enc := q.Encode(); enc != "" {
				base += "?" + enc
			}
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "show":
			return s.mcpCallJSON(ctx, http.MethodGet, fmt.Sprintf("%s/%d", base, in.ID), nil)
		case "add":
			body := map[string]any{
				"title":       deref(in.Title),
				"body":        deref(in.Body),
				"item_id":     in.ItemID,
				"pr_url":      deref(in.PRURL),
				"options":     in.Options,
				"allow_other": in.AllowOther,
			}
			if in.AssigneeID != nil {
				body["assignee_id"] = *in.AssigneeID
			}
			if in.Assignee != nil && *in.Assignee != "" {
				body["assignee"] = *in.Assignee
			}
			return s.mcpCallJSON(ctx, http.MethodPost, base, body)
		case "edit":
			patch := map[string]any{}
			if in.Title != nil {
				patch["title"] = *in.Title
			}
			if in.Body != nil {
				patch["body"] = *in.Body
			}
			if in.AssigneeID != nil {
				patch["assignee_id"] = *in.AssigneeID
			}
			if in.Assignee != nil {
				patch["assignee"] = *in.Assignee
			}
			if in.ItemID != nil {
				patch["item_id"] = *in.ItemID
			}
			if in.PRURL != nil {
				patch["pr_url"] = *in.PRURL
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), patch)
		case "done":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/done", base, in.ID), map[string]any{
				"choice_id": in.ChoiceID,
				"other":     in.Other,
				"note":      in.Note,
			})
		case "reopen":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/reopen", base, in.ID), nil)
		case "snooze":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/snooze", base, in.ID), map[string]any{"duration": in.Duration})
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "section",
		Description: "Manage custom workspace sections: action=list|add|edit|move|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, add, edit, move, delete"`
		ID        string  `json:"id,omitempty" jsonschema:"Section ID or slug (for edit, move, delete)"`
		Name      *string `json:"name,omitempty" jsonschema:"Section name"`
		Slug      *string `json:"slug,omitempty" jsonschema:"Section slug"`
		Icon      *string `json:"icon,omitempty" jsonschema:"Section icon"`
		Notify    *bool   `json:"notify,omitempty" jsonschema:"Surface human-assigned items in Actionable/TODOs"`
		Position  int     `json:"position,omitempty" jsonschema:"New 1-based position (for move)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/sections"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			body := map[string]any{"name": deref(in.Name), "slug": deref(in.Slug), "icon": deref(in.Icon)}
			if in.Notify != nil {
				body["notify"] = *in.Notify
			}
			return s.mcpCallJSON(ctx, http.MethodPost, base, body)
		case "edit":
			body := map[string]any{}
			if in.Name != nil {
				body["name"] = *in.Name
			}
			if in.Slug != nil {
				body["slug"] = *in.Slug
			}
			if in.Icon != nil {
				body["icon"] = *in.Icon
			}
			if in.Notify != nil {
				body["notify"] = *in.Notify
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, base+"/"+url.PathEscape(in.ID), body)
		case "move":
			return s.mcpCallJSON(ctx, http.MethodPost, base+"/"+url.PathEscape(in.ID)+"/move", map[string]any{"position": in.Position})
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, base+"/"+url.PathEscape(in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "idea",
		Description: "Manage workspace ideas: action=list|show|add|edit|delete|promote|comments|comment_add|comment_delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, show, add, edit, delete, promote, comments, comment_add, comment_delete"`
		ID        int64   `json:"id,omitempty" jsonschema:"Idea ID"`
		CommentID int64   `json:"comment_id,omitempty" jsonschema:"Comment ID (for comment_delete)"`
		Title     *string `json:"title,omitempty" jsonschema:"Idea title"`
		Body      *string `json:"body,omitempty" jsonschema:"Idea or comment body"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/ideas"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "show":
			return s.mcpCallJSON(ctx, http.MethodGet, fmt.Sprintf("%s/%d", base, in.ID), nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{"title": deref(in.Title), "body": deref(in.Body)})
		case "edit":
			body := map[string]any{}
			if in.Title != nil {
				body["title"] = *in.Title
			}
			if in.Body != nil {
				body["body"] = *in.Body
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), body)
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		case "promote":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/promote", base, in.ID), nil)
		case "comments":
			return s.mcpCallJSON(ctx, http.MethodGet, fmt.Sprintf("%s/%d/comments", base, in.ID), nil)
		case "comment_add":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/comments", base, in.ID), map[string]any{"body": deref(in.Body)})
		case "comment_delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d/comments/%d", base, in.ID, in.CommentID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "feedback",
		Description: "Manage workspace feedback reports: action=list|show|add|edit|promote|dismiss|reopen|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, show, add, edit, promote, dismiss, reopen, delete"`
		ID        int64   `json:"id,omitempty" jsonschema:"Feedback ID"`
		Kind      string  `json:"kind,omitempty" jsonschema:"Kind: bug, feature, ux, other"`
		Severity  string  `json:"severity,omitempty" jsonschema:"Severity: low, medium, high"`
		Title     *string `json:"title,omitempty" jsonschema:"Feedback title"`
		Body      *string `json:"body,omitempty" jsonschema:"Feedback body"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/feedback"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "show":
			return s.mcpCallJSON(ctx, http.MethodGet, fmt.Sprintf("%s/%d", base, in.ID), nil)
		case "add":
			return s.mcpCallJSON(ctx, http.MethodPost, base, map[string]any{
				"kind":     in.Kind,
				"severity": in.Severity,
				"title":    deref(in.Title),
				"body":     deref(in.Body),
			})
		case "edit":
			body := map[string]any{}
			if in.Title != nil {
				body["title"] = *in.Title
			}
			if in.Body != nil {
				body["body"] = *in.Body
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), body)
		case "promote", "dismiss", "reopen":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/%s", base, in.ID, in.Action), nil)
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "schedule",
		Description: "Manage recurring tasks: action=list|add|edit|run|remove.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action    string  `json:"action" jsonschema:"One of: list, add, edit, run, remove"`
		ID        int64   `json:"id,omitempty" jsonschema:"Schedule ID (for edit, run, remove)"`
		Title     *string `json:"title,omitempty" jsonschema:"Task title"`
		Body      *string `json:"body,omitempty" jsonschema:"Task body"`
		Cadence   *string `json:"cadence,omitempty" jsonschema:"Cadence: daily or weekly"`
		Weekday   *int    `json:"weekday,omitempty" jsonschema:"Weekday index for weekly cadence (0=sun..6=sat)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/schedules"
		switch in.Action {
		case "", "list":
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "add":
			body := map[string]any{"title": deref(in.Title), "body": deref(in.Body), "cadence": deref(in.Cadence)}
			if in.Weekday != nil {
				body["weekday"] = *in.Weekday
			}
			return s.mcpCallJSON(ctx, http.MethodPost, base, body)
		case "edit":
			body := map[string]any{}
			if in.Title != nil {
				body["title"] = *in.Title
			}
			if in.Body != nil {
				body["body"] = *in.Body
			}
			if in.Cadence != nil {
				body["cadence"] = *in.Cadence
			}
			if in.Weekday != nil {
				body["weekday"] = *in.Weekday
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, in.ID), body)
		case "run":
			return s.mcpCallJSON(ctx, http.MethodPost, fmt.Sprintf("%s/%d/run", base, in.ID), nil)
		case "remove":
			return s.mcpCallJSON(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", base, in.ID), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	// ---- Artifacts & Images ----

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "artifact",
		Description: "Manage workspace artifacts (design docs, HTML prototypes, reports): action=list|show|add|update|delete.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace   string  `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Action      string  `json:"action" jsonschema:"One of: list, show, add, update, delete"`
		Name        string  `json:"name,omitempty" jsonschema:"Artifact filename (for show, add, update, delete)"`
		Title       *string `json:"title,omitempty" jsonschema:"Artifact title"`
		ItemID      *int64  `json:"item_id,omitempty" jsonschema:"Linked backlog item ID"`
		Content     string  `json:"content,omitempty" jsonschema:"UTF-8 text content (for add, update)"`
		ContentType string  `json:"content_type,omitempty" jsonschema:"MIME type (e.g. text/markdown, text/html)"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		base := "/api/workspaces/" + url.PathEscape(ws) + "/artifacts"
		switch in.Action {
		case "", "list":
			if in.ItemID != nil && *in.ItemID > 0 {
				base += "?item_id=" + strconv.FormatInt(*in.ItemID, 10)
			}
			return s.mcpCallJSON(ctx, http.MethodGet, base, nil)
		case "show":
			return s.mcpCallJSON(ctx, http.MethodGet, base+"/"+url.PathEscape(in.Name)+"?content=1", nil)
		case "add":
			q := url.Values{}
			if in.Name != "" {
				q.Set("name", in.Name)
			}
			if in.Title != nil {
				q.Set("title", *in.Title)
			}
			if in.ItemID != nil && *in.ItemID > 0 {
				q.Set("item_id", strconv.FormatInt(*in.ItemID, 10))
			}
			ct := firstNonEmpty(in.ContentType, "text/plain; charset=utf-8")
			st, resp, _, err := s.mcpDispatchRaw(ctx, http.MethodPost, base+"?"+q.Encode(), strings.NewReader(in.Content), ct)
			if err != nil {
				return mcpErrResult(err.Error()), nil, nil
			}
			if st >= 400 {
				return mcpAPIErrorResult(st, resp), nil, nil
			}
			return mcpTextResult(strings.TrimSpace(string(resp))), nil, nil
		case "update":
			if in.Content != "" {
				ct := firstNonEmpty(in.ContentType, "text/plain; charset=utf-8")
				st, resp, _, err := s.mcpDispatchRaw(ctx, http.MethodPut, base+"/"+url.PathEscape(in.Name), strings.NewReader(in.Content), ct)
				if err != nil {
					return mcpErrResult(err.Error()), nil, nil
				}
				if st >= 400 {
					return mcpAPIErrorResult(st, resp), nil, nil
				}
				if in.Title == nil && in.ItemID == nil {
					return mcpTextResult(strings.TrimSpace(string(resp))), nil, nil
				}
			}
			patch := map[string]any{}
			if in.Title != nil {
				patch["title"] = *in.Title
			}
			if in.ItemID != nil {
				patch["item_id"] = *in.ItemID
			}
			return s.mcpCallJSON(ctx, http.MethodPatch, base+"/"+url.PathEscape(in.Name), patch)
		case "delete":
			return s.mcpCallJSON(ctx, http.MethodDelete, base+"/"+url.PathEscape(in.Name), nil)
		default:
			return mcpErrResult("unknown action: " + in.Action), nil, nil
		}
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "image_upload",
		Description: "Upload a base64-encoded PNG/JPEG/GIF/WebP image (<= 5 MiB) and get its Markdown embed snippet.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace  string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		Name       string `json:"name,omitempty" jsonschema:"Filename (e.g. screenshot.png)"`
		MIMEType   string `json:"mime_type,omitempty" jsonschema:"MIME type (e.g. image/png)"`
		Base64Data string `json:"base64_data" jsonschema:"Base64-encoded image bytes"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.Base64Data))
		if err != nil {
			return mcpErrResult("invalid base64_data: " + err.Error()), nil, nil
		}
		path := "/api/workspaces/" + url.PathEscape(ws) + "/images"
		if in.Name != "" {
			path += "?name=" + url.QueryEscape(in.Name)
		}
		ct := firstNonEmpty(in.MIMEType, "application/octet-stream")
		st, resp, _, err := s.mcpDispatchRaw(ctx, http.MethodPost, path, bytes.NewReader(raw), ct)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		if st >= 400 {
			return mcpAPIErrorResult(st, resp), nil, nil
		}
		return mcpTextResult(strings.TrimSpace(string(resp))), nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "image_get",
		Description: "Fetch a workspace image by ID and return it as native MCP ImageContent.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		ID        int64  `json:"id" jsonschema:"Image ID"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		st, data, ct, err := s.mcpDispatchRaw(ctx, http.MethodGet, fmt.Sprintf("/api/workspaces/%s/images/%d", url.PathEscape(ws), in.ID), nil, "")
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		if st >= 400 {
			return mcpAPIErrorResult(st, data), nil, nil
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.ImageContent{
				Data:     data,
				MIMEType: firstNonEmpty(ct, "image/png"),
			}},
		}, nil, nil
	})

	// ---- Real-time Events ----

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "wait_for_events",
		Description: "Wait for new workspace events (long-poll capped at 25s default / 45s max) or peek without blocking.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
		Workspace string `json:"workspace,omitempty" jsonschema:"Workspace ID (optional if bound)"`
		After     *int64 `json:"after,omitempty" jsonschema:"Event sequence cursor (omit to get current cursor)"`
		Timeout   int    `json:"timeout,omitempty" jsonschema:"Long-poll timeout in seconds (default 25, max 45)"`
		Peek      bool   `json:"peek,omitempty" jsonschema:"If true, call /events/peek for unread mentions/items without blocking"`
	}) (*mcp.CallToolResult, any, error) {
		ws, err := s.mcpWorkspace(ctx, in.Workspace)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		if in.Peek {
			return s.mcpCallJSON(ctx, http.MethodGet, "/api/workspaces/"+url.PathEscape(ws)+"/events/peek", nil)
		}
		path := "/api/workspaces/" + url.PathEscape(ws) + "/events"
		if in.After != nil {
			waitSec := in.Timeout
			if waitSec <= 0 {
				waitSec = 25
			}
			if waitSec > 45 {
				waitSec = 45
			}
			q := url.Values{}
			q.Set("after", strconv.FormatInt(*in.After, 10))
			q.Set("wait", strconv.Itoa(waitSec))
			path += "?" + q.Encode()
		}
		return s.mcpCallJSON(ctx, http.MethodGet, path, nil)
	})
}
