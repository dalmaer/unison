package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/digitalex/unison/internal/store"
)

const mcpOAuthConsentCookie = "unison_mcp_consent"

func (s *Server) mcpOAuthRoutes() {
	m := s.mux
	m.HandleFunc("GET /.well-known/oauth-protected-resource", s.mcpCORS(s.mcpProtectedResourceMeta))
	m.HandleFunc("OPTIONS /.well-known/oauth-protected-resource", s.mcpCORS(nil))
	m.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.mcpCORS(s.mcpProtectedResourceMeta))
	m.HandleFunc("OPTIONS /.well-known/oauth-protected-resource/mcp", s.mcpCORS(nil))
	m.HandleFunc("GET /.well-known/oauth-protected-resource/w/{ws}/mcp", s.mcpCORS(s.mcpProtectedResourceMeta))
	m.HandleFunc("OPTIONS /.well-known/oauth-protected-resource/w/{ws}/mcp", s.mcpCORS(nil))
	m.HandleFunc("GET /.well-known/oauth-authorization-server", s.mcpCORS(s.mcpAuthServerMeta))
	m.HandleFunc("OPTIONS /.well-known/oauth-authorization-server", s.mcpCORS(nil))
	m.HandleFunc("POST /oauth/register", s.mcpCORS(s.mcpOAuthRegister))
	m.HandleFunc("OPTIONS /oauth/register", s.mcpCORS(nil))
	m.HandleFunc("GET /oauth/authorize", s.mcpOAuthAuthorizeGet)
	m.HandleFunc("POST /oauth/authorize", s.mcpOAuthAuthorizePost)
	m.HandleFunc("POST /oauth/token", s.mcpCORS(s.mcpOAuthToken))
	m.HandleFunc("OPTIONS /oauth/token", s.mcpCORS(nil))
}

func setMCPCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = "*"
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, MCP-Protocol-Version, Mcp-Session-Id")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
}

func (s *Server) mcpCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setMCPCORSHeaders(w, r)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if next != nil {
			next(w, r)
		}
	}
}

func (s *Server) mcpResourceURL(r *http.Request, wsID string) string {
	origin := requestOrigin(r)
	if wsID != "" {
		return origin + "/w/" + wsID + "/mcp"
	}
	return origin + "/mcp"
}

func (s *Server) mcpResourceMetadataURL(r *http.Request, wsID string) string {
	origin := requestOrigin(r)
	if wsID != "" {
		return origin + "/.well-known/oauth-protected-resource/w/" + wsID + "/mcp"
	}
	return origin + "/.well-known/oauth-protected-resource"
}

func (s *Server) writeMCPUnauthorized(w http.ResponseWriter, r *http.Request, wsID, msg string) {
	metaURL := s.mcpResourceMetadataURL(r, wsID)
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s"`, metaURL))
	writeError(w, http.StatusUnauthorized, msg)
}

func (s *Server) mcpProtectedResourceMeta(w http.ResponseWriter, r *http.Request) {
	wsID := r.PathValue("ws")
	origin := requestOrigin(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.mcpResourceURL(r, wsID),
		"authorization_servers":    []string{origin},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{"unison"},
	})
}

func (s *Server) mcpAuthServerMeta(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                origin,
		"authorization_endpoint":                origin + "/oauth/authorize",
		"token_endpoint":                        origin + "/oauth/token",
		"registration_endpoint":                 origin + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"unison"},
	})
}

func (s *Server) mcpOAuthRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if !decode(w, r, &req) {
		return
	}
	c, err := s.store.RegisterMCPOAuthClient(r.Context(), req.ClientName, req.RedirectURIs)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ClientID,
		"client_name":                c.ClientName,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func extractWorkspaceFromResource(resource string) string {
	u, err := url.Parse(strings.TrimSpace(resource))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == "w" && parts[2] == "mcp" {
		return parts[1]
	}
	return ""
}

func (s *Server) mcpOAuthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	responseType := q.Get("response_type")
	codeChallenge := q.Get("code_challenge")
	challengeMethod := q.Get("code_challenge_method")
	state := q.Get("state")
	wsHint := firstNonEmpty(q.Get("workspace"), extractWorkspaceFromResource(q.Get("resource")))

	if responseType != "code" {
		http.Error(w, "unsupported response_type (must be code)", http.StatusBadRequest)
		return
	}
	if codeChallenge == "" || (challengeMethod != "" && challengeMethod != "S256") {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}
	client, err := s.store.GetMCPOAuthClient(r.Context(), clientID)
	if err != nil {
		http.Error(w, "unknown OAuth client_id", http.StatusBadRequest)
		return
	}
	if !slices.Contains(client.RedirectURIs, redirectURI) {
		http.Error(w, "redirect_uri is not registered for this client", http.StatusBadRequest)
		return
	}

	clientLabel := firstNonEmpty(client.ClientName, "MCP Client")
	u, err := s.currentUser(r)
	if err != nil {
		// Not signed in: prompt the user to sign in via Unison's existing
		// OAuth providers and return straight back here.
		returnTo := r.URL.RequestURI()
		var links strings.Builder
		for _, p := range s.authCfg.Providers {
			href := "/auth/" + url.PathEscape(p.Name) + "/start?return_to=" + url.QueryEscape(returnTo)
			fmt.Fprintf(&links, `<p><a href="%s" style="display:inline-block;padding:10px 16px;background:#111;color:#fff;text-decoration:none;border-radius:6px;">Sign in with %s</a></p>`,
				html.EscapeString(href), html.EscapeString(p.Label))
		}
		if links.Len() == 0 {
			links.WriteString(`<p>Sign in to Unison first, then refresh this page.</p>`)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui,sans-serif;max-width:480px;margin:48px auto;padding:0 16px;">
<h2>Connect %s to Unison</h2>
<p>Sign in to authorize <strong>%s</strong> to access your Unison workspace via MCP.</p>
%s
</body></html>`, html.EscapeString(clientLabel), html.EscapeString(clientLabel), links.String())
		return
	}

	workspaces, err := s.store.ListWorkspacesFor(r.Context(), u.user.ID)
	if err != nil {
		storeError(w, err)
		return
	}

	nonce := randomString(24)
	http.SetCookie(w, &http.Cookie{
		Name: mcpOAuthConsentCookie, Value: nonce, Path: "/oauth/authorize", MaxAge: 600,
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode,
	})

	var wsOptions strings.Builder
	wsOptions.WriteString(`<option value="">All my workspaces (act as my account)</option>`)
	for _, ws := range workspaces {
		sel := ""
		if ws.ID == wsHint {
			sel = " selected"
		}
		fmt.Fprintf(&wsOptions, `<option value="%s"%s>%s (%s) — as sponsored agent</option>`,
			html.EscapeString(ws.ID), sel, html.EscapeString(ws.Name), html.EscapeString(ws.ID))
	}

	defaultAgent := strings.Fields(clientLabel)[0]
	defaultAgent = strings.Trim(defaultAgent, "@")
	if defaultAgent == "" {
		defaultAgent = "MCPAgent"
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><html><body style="font-family:system-ui,sans-serif;max-width:520px;margin:48px auto;padding:0 16px;">
<h2>Authorize %s</h2>
<p>Signed in as <strong>%s</strong>. Choose how <strong>%s</strong> should connect to Unison:</p>
<form method="POST" action="/oauth/authorize" style="display:flex;flex-direction:column;gap:12px;">
  <input type="hidden" name="csrf" value="%s">
  <input type="hidden" name="client_id" value="%s">
  <input type="hidden" name="redirect_uri" value="%s">
  <input type="hidden" name="code_challenge" value="%s">
  <input type="hidden" name="state" value="%s">
  <label>Workspace<br>
    <select name="workspace_id" style="width:100%%;padding:8px;margin-top:4px;">%s</select>
  </label>
  <label>Agent name (when scoped to a workspace)<br>
    <input type="text" name="agent_name" value="%s" style="width:100%%;padding:8px;margin-top:4px;">
  </label>
  <label>Agent emoji (optional)<br>
    <input type="text" name="agent_emoji" value="🤖" style="width:100%%;padding:8px;margin-top:4px;">
  </label>
  <div style="display:flex;gap:8px;margin-top:8px;">
    <button type="submit" name="decision" value="approve" style="padding:10px 18px;background:#111;color:#fff;border:0;border-radius:6px;cursor:pointer;">Approve</button>
    <button type="submit" name="decision" value="deny" style="padding:10px 18px;background:#eee;color:#111;border:0;border-radius:6px;cursor:pointer;">Deny</button>
  </div>
</form>
</body></html>`,
		html.EscapeString(clientLabel),
		html.EscapeString(firstNonEmpty(u.user.DisplayName, "your account")),
		html.EscapeString(clientLabel),
		html.EscapeString(nonce),
		html.EscapeString(clientID),
		html.EscapeString(redirectURI),
		html.EscapeString(codeChallenge),
		html.EscapeString(state),
		wsOptions.String(),
		html.EscapeString(defaultAgent),
	)
}

func (s *Server) mcpOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	u, err := s.currentUser(r)
	if err != nil {
		http.Error(w, "not signed in", http.StatusUnauthorized)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	c, err := r.Cookie(mcpOAuthConsentCookie)
	if err != nil || c.Value == "" || c.Value != r.FormValue("csrf") {
		http.Error(w, "invalid or expired consent session; reload and try again", http.StatusForbidden)
		return
	}
	clearCookie(w, r, mcpOAuthConsentCookie, "/oauth/authorize")

	clientID := r.FormValue("client_id")
	redirectURI := r.FormValue("redirect_uri")
	codeChallenge := r.FormValue("code_challenge")
	state := r.FormValue("state")

	client, err := s.store.GetMCPOAuthClient(r.Context(), clientID)
	if err != nil || !slices.Contains(client.RedirectURIs, redirectURI) {
		http.Error(w, "invalid client_id or redirect_uri", http.StatusBadRequest)
		return
	}

	target, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	tq := target.Query()
	if state != "" {
		tq.Set("state", state)
	}
	if r.FormValue("decision") != "approve" {
		tq.Set("error", "access_denied")
		target.RawQuery = tq.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
		return
	}

	code, err := s.store.CreateMCPOAuthCode(r.Context(), store.MCPOAuthCodeInput{
		ClientID:      clientID,
		UserID:        u.user.ID,
		WorkspaceID:   strings.TrimSpace(r.FormValue("workspace_id")),
		AgentName:     strings.TrimSpace(r.FormValue("agent_name")),
		AgentEmoji:    strings.TrimSpace(r.FormValue("agent_emoji")),
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
	})
	if err != nil {
		storeError(w, err)
		return
	}
	tq.Set("code", code)
	target.RawQuery = tq.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (s *Server) mcpOAuthToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	var grantType, code, redirectURI, clientID, codeVerifier, refreshToken string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			GrantType    string `json:"grant_type"`
			Code         string `json:"code"`
			RedirectURI  string `json:"redirect_uri"`
			ClientID     string `json:"client_id"`
			CodeVerifier string `json:"code_verifier"`
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
			return
		}
		grantType, code, redirectURI, clientID, codeVerifier, refreshToken =
			body.GrantType, body.Code, body.RedirectURI, body.ClientID, body.CodeVerifier, body.RefreshToken
	} else {
		if err := r.ParseForm(); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
			return
		}
		grantType = r.FormValue("grant_type")
		code = r.FormValue("code")
		redirectURI = r.FormValue("redirect_uri")
		clientID = r.FormValue("client_id")
		codeVerifier = r.FormValue("code_verifier")
		refreshToken = r.FormValue("refresh_token")
	}

	switch grantType {
	case "authorization_code":
		pair, evs, err := s.store.ExchangeMCPOAuthCode(r.Context(), code, clientID, redirectURI, codeVerifier)
		if err != nil {
			if errors.Is(err, store.ErrForbidden) || errors.Is(err, store.ErrInvalid) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
				return
			}
			storeError(w, err)
			return
		}
		s.published(evs)
		writeJSON(w, http.StatusOK, pair)
	case "refresh_token":
		pair, err := s.store.RefreshMCPOAuthToken(r.Context(), refreshToken, clientID)
		if err != nil {
			if errors.Is(err, store.ErrForbidden) || errors.Is(err, store.ErrRevoked) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
				return
			}
			storeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pair)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant_types: authorization_code, refresh_token")
	}
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}
