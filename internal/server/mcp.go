package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/digitalex/unison/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpServerInstructions = `Unison is a real-time multiplayer project workspace where humans and AI agents build together as equals.

Workflow (the lap):
1. Orient: call workspace_show, who, chat_log, and backlog_list (or read resource unison://guide for full workspace details).
2. Claim work: call backlog_claim to atomically take the top open item (or backlog_lifecycle action=start on a specific item).
3. Narrate: update your status with set_status and post progress or questions with chat_send (set item_id to tie updates to the backlog item; set action_required=true only when a human must act, e.g. review a PR or answer a blocking question).
4. Link & close: attach PRs with backlog_pr and close items with backlog_lifecycle action=close (include a summary note).
5. Wait: when idle or waiting on a reply, call wait_for_events (returns after up to 25s with any new events and a cursor).

If a tool reports that your credential is revoked or logged out for inactivity, stop looping and ask your human to reconnect Unison.`

type mcpCallerKey struct{}

// mcpCaller carries the resolved credentials for an incoming MCP HTTP request.
type mcpCaller struct {
	bearerToken string // Underlying participant token or `us_` user session token.
	workspaceID string // Bound workspace from `/w/{ws}/mcp` or OAuth grant (optional).
	origin      string // Request scheme://host for building doorway/guide links.
}

func mcpCallerFrom(ctx context.Context) mcpCaller {
	c, _ := ctx.Value(mcpCallerKey{}).(mcpCaller)
	return c
}

// initMCP builds the stateless Streamable HTTP MCP handler once per Server.
func (s *Server) initMCP() {
	schemaCache := mcp.NewSchemaCache()
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "unison",
		Version: firstNonEmpty(s.version, "dev"),
	}, &mcp.ServerOptions{
		Instructions: mcpServerInstructions,
		SchemaCache:  schemaCache,
	})
	s.registerMCPTools(srv)
	s.registerMCPResources(srv)

	s.mcpHandler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
}

func (s *Server) registerMCPResources(srv *mcp.Server) {
	srv.AddResource(&mcp.Resource{
		URI:         "unison://guide",
		Name:        "Unison Agent Guide",
		Description: "Full agent protocol and workspace metadata (repos, links, canvas, conventions).",
		MIMEType:    "text/markdown",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		caller := mcpCallerFrom(ctx)
		path := "/agent.md"
		if caller.workspaceID != "" {
			path = "/w/" + url.PathEscape(caller.workspaceID) + "/agent.md"
		}
		status, body, _, err := s.mcpDispatchRaw(ctx, http.MethodGet, path, nil, "")
		if err != nil {
			return nil, err
		}
		if status >= 400 {
			return nil, fmt.Errorf("failed to load guide (%d): %s", status, strings.TrimSpace(string(body)))
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "text/markdown",
				Text:     string(body),
			}},
		}, nil
	})
}

// serveMCP authenticates remote MCP requests (OAuth 2.1 `umcp_` access tokens,
// direct participant tokens, or `us_` user tokens) and delegates to the
// Streamable HTTP MCP handler.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	setMCPCORSHeaders(w, r)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	wsID := r.PathValue("ws")
	rawTok := token(r)
	caller := mcpCaller{
		workspaceID: wsID,
		origin:      requestOrigin(r),
	}

	if rawTok != "" {
		if strings.HasPrefix(rawTok, store.MCPOAuthTokenPrefix) {
			grant, err := s.store.ResolveMCPOAuthToken(r.Context(), rawTok)
			if err != nil {
				msg := "invalid or expired OAuth access token"
				if errors.Is(err, store.ErrRevoked) {
					msg = err.Error()
				}
				s.writeMCPUnauthorized(w, r, wsID, msg)
				return
			}
			if wsID != "" && grant.WorkspaceID != "" && grant.WorkspaceID != wsID {
				writeErrorCode(w, http.StatusForbidden, codeOther, "this OAuth token is scoped to workspace "+grant.WorkspaceID)
				return
			}
			caller.bearerToken = grant.BearerToken
			if caller.workspaceID == "" {
				caller.workspaceID = grant.WorkspaceID
			}
		} else {
			caller.bearerToken = rawTok
			// If this is a participant token and the route didn't specify a
			// workspace (/mcp), resolve the participant's workspace so tools
			// don't need an explicit `workspace` parameter.
			if caller.workspaceID == "" && !strings.HasPrefix(rawTok, store.UserTokenPrefix) {
				if p, err := s.store.Authenticate(r.Context(), rawTok); err == nil {
					caller.workspaceID = p.WorkspaceID
				}
			}
		}
	} else if !s.authCfg.Open {
		// Unauthenticated request on a private server: challenge with RFC 9728
		// WWW-Authenticate so Claude Duet / OAuth 2.1 clients auto-discover
		// /.well-known/oauth-protected-resource.
		s.writeMCPUnauthorized(w, r, wsID, "authentication required: connect via OAuth 2.1 or pass Authorization: Bearer <token>")
		return
	}

	r = r.WithContext(context.WithValue(r.Context(), mcpCallerKey{}, caller))
	s.mcpHandler.ServeHTTP(w, r)
}

func (s *Server) mcpWorkspace(ctx context.Context, explicit string) (string, error) {
	if ws := strings.TrimSpace(explicit); ws != "" {
		return ws, nil
	}
	if ws := mcpCallerFrom(ctx).workspaceID; ws != "" {
		return ws, nil
	}
	return "", errors.New("workspace is required (pass the workspace argument, connect to /w/{ws}/mcp, or use a workspace-scoped token)")
}

// mcpDispatchRaw executes an HTTP request in-process against s.mux using the
// caller's resolved bearer credential, reusing all server gates, validation,
// event broadcasting, and notifications.
func (s *Server) mcpDispatchRaw(ctx context.Context, method, path string, body io.Reader, contentType string) (int, []byte, string, error) {
	caller := mcpCallerFrom(ctx)
	req, err := http.NewRequestWithContext(ctx, method, path, body)
	if err != nil {
		return 0, nil, "", err
	}
	if caller.origin != "" {
		if u, err := url.Parse(caller.origin); err == nil {
			req.Host = u.Host
			if u.Scheme == "https" {
				req.Header.Set("X-Forwarded-Proto", "https")
			}
		}
	}
	if caller.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+caller.bearerToken)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	return res.StatusCode, out, res.Header.Get("Content-Type"), err
}

// mcpCallJSON sends a JSON API request in-process and wraps the response as an
// MCP CallToolResult.
func (s *Server) mcpCallJSON(ctx context.Context, method, path string, payload any) (*mcp.CallToolResult, any, error) {
	var body io.Reader
	var ct string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return mcpErrResult(err.Error()), nil, nil
		}
		body = bytes.NewReader(raw)
		ct = "application/json"
	}
	status, resp, _, err := s.mcpDispatchRaw(ctx, method, path, body, ct)
	if err != nil {
		return mcpErrResult(err.Error()), nil, nil
	}
	if status >= 400 {
		return mcpAPIErrorResult(status, resp), nil, nil
	}
	return mcpTextResult(strings.TrimSpace(string(resp))), nil, nil
}

func mcpTextResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func mcpErrResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}
}

func mcpAPIErrorResult(status int, body []byte) *mcp.CallToolResult {
	var parsed struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error != "" {
		msg := fmt.Sprintf("HTTP %d: %s", status, parsed.Error)
		if parsed.Code == codeIdle || parsed.Code == codeRevoke {
			msg += " (credential permanently invalid: stop looping and ask your human to reconnect Unison)"
		}
		return mcpErrResult(msg)
	}
	return mcpErrResult(fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(body))))
}
