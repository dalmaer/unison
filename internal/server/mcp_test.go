package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/digitalex/unison/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if b.token != "" {
		clone.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(clone)
}

func connectMCPClient(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint: endpoint,
		HTTPClient: &http.Client{
			Transport: bearerRoundTripper{base: http.DefaultTransport, token: token},
		},
	}
	sess, err := client.Connect(t.Context(), transport, nil)
	if err != nil {
		t.Fatalf("mcp Connect(%s): %v", endpoint, err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestMCPDiscoveryAndChallenge(t *testing.T) {
	ts, st := newServer(t)
	ws, _, err := st.CreateWorkspace(t.Context(), "MCP Space", "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated POST /mcp must return 401 with RFC 9728 WWW-Authenticate.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /mcp status = %d; want 401", resp.StatusCode)
	}
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, ts.URL+"/.well-known/oauth-protected-resource") {
		t.Fatalf("WWW-Authenticate = %q; want resource_metadata URL", wwwAuth)
	}

	// Workspace-scoped challenge points to workspace-scoped metadata.
	resp, err = http.Post(ts.URL+"/w/"+ws.ID+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /w/%s/mcp status = %d; want 401", ws.ID, resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got, "/.well-known/oauth-protected-resource/w/"+ws.ID+"/mcp") {
		t.Fatalf("workspace WWW-Authenticate = %q", got)
	}

	// Protected resource metadata & auth server metadata.
	code, body := get(t, ts.URL+"/.well-known/oauth-protected-resource")
	if code != 200 || !strings.Contains(body, `"authorization_servers"`) {
		t.Fatalf("protected resource meta = %d %s", code, body)
	}
	code, body = get(t, ts.URL+"/.well-known/oauth-authorization-server")
	if code != 200 || !strings.Contains(body, `"registration_endpoint"`) || !strings.Contains(body, `"S256"`) {
		t.Fatalf("auth server meta = %d %s", code, body)
	}
}

func TestMCPOAuth21EndToEnd(t *testing.T) {
	ts, st := newServer(t)
	ctx := t.Context()

	user, err := st.LoginWithProvider(ctx, "github", store.Profile{
		Subject: "gh-1", Email: "dalmaer@example.com", EmailVerified: true, Name: "Dion",
	})
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := st.CreateWorkspaceFor(ctx, user.ID, "Unison MCP", "https://github.com/digitalex/unison", "")
	if err != nil {
		t.Fatal(err)
	}
	sessTok, _, err := st.CreateSession(ctx, user.ID, store.SessionBrowser, "test")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Dynamic Client Registration (RFC 7591).
	regBody := `{"client_name":"Claude Duet","redirect_uris":["https://claude.ai/api/mcp/auth_callback"]}`
	regResp, err := http.Post(ts.URL+"/oauth/register", "application/json", strings.NewReader(regBody))
	if err != nil {
		t.Fatal(err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(regResp.Body)
		t.Fatalf("POST /oauth/register = %d: %s", regResp.StatusCode, raw)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(regResp.Body).Decode(&reg); err != nil || reg.ClientID == "" {
		t.Fatalf("decode register response: %v (%+v)", err, reg)
	}

	// 2. GET /oauth/authorize as signed-in user.
	verifier := "test-pkce-verifier-0123456789abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	jar, _ := cookiejar.New(nil)
	uBase, _ := url.Parse(ts.URL)
	jar.SetCookies(uBase, []*http.Cookie{{Name: sessionCookie, Value: sessTok, Path: "/"}})
	browser := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	authURL := ts.URL + "/oauth/authorize?" + url.Values{
		"client_id":             {reg.ClientID},
		"redirect_uri":          {"https://claude.ai/api/mcp/auth_callback"},
		"response_type":         {"code"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"xyz123"},
		"resource":              {ts.URL + "/w/" + ws.ID + "/mcp"},
	}.Encode()
	getResp, err := browser.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /oauth/authorize = %d: %s", getResp.StatusCode, htmlBytes)
	}
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(htmlBytes)
	if len(m) != 2 {
		t.Fatalf("consent page missing csrf nonce: %s", htmlBytes)
	}
	csrfNonce := string(m[1])

	// 3. POST /oauth/authorize approving workspace-scoped sponsored agent.
	postResp, err := browser.PostForm(ts.URL+"/oauth/authorize", url.Values{
		"csrf":           {csrfNonce},
		"client_id":      {reg.ClientID},
		"redirect_uri":   {"https://claude.ai/api/mcp/auth_callback"},
		"code_challenge": {challenge},
		"state":          {"xyz123"},
		"workspace_id":   {ws.ID},
		"agent_name":     {"ClaudeDuet"},
		"agent_emoji":    {"🤖"},
		"decision":       {"approve"},
	})
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusFound {
		t.Fatalf("POST /oauth/authorize = %d; want 302", postResp.StatusCode)
	}
	loc, err := url.Parse(postResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Query().Get("state") != "xyz123" || loc.Query().Get("code") == "" {
		t.Fatalf("unexpected redirect location: %s", loc)
	}
	authCode := loc.Query().Get("code")

	// 4. POST /oauth/token with PKCE verifier.
	tokResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"redirect_uri":  {"https://claude.ai/api/mcp/auth_callback"},
		"client_id":     {reg.ClientID},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(tokResp.Body)
		t.Fatalf("POST /oauth/token = %d: %s", tokResp.StatusCode, raw)
	}
	var tokPair store.MCPOAuthTokenPair
	if err := json.NewDecoder(tokResp.Body).Decode(&tokPair); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tokPair.AccessToken, store.MCPOAuthTokenPrefix) || tokPair.RefreshToken == "" {
		t.Fatalf("unexpected token pair: %+v", tokPair)
	}

	// 5. Connect real MCP client with the OAuth access token.
	sess := connectMCPClient(t, ts.URL+"/w/"+ws.ID+"/mcp", tokPair.AccessToken)

	toolsRes, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) < 20 {
		t.Fatalf("ListTools returned %d tools; want >= 20", len(toolsRes.Tools))
	}

	// Read unison://guide resource.
	guideRes, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "unison://guide"})
	if err != nil {
		t.Fatalf("ReadResource(unison://guide): %v", err)
	}
	if len(guideRes.Contents) == 0 || !strings.Contains(guideRes.Contents[0].Text, "Unison MCP") {
		t.Fatalf("unexpected guide contents: %+v", guideRes.Contents)
	}

	// whoami should show our sponsored agent.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("whoami failed: err=%v res=%+v", err, res)
	}
	whoText := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(whoText, `"ClaudeDuet"`) {
		t.Fatalf("whoami = %s; want ClaudeDuet", whoText)
	}

	// Send chat message, add backlog item, claim, and close it.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "chat_send",
		Arguments: map[string]any{"body": "Hello from Claude Duet over MCP!"},
	})
	if err != nil || res.IsError {
		t.Fatalf("chat_send failed: err=%v res=%+v", err, res)
	}

	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "backlog_add",
		Arguments: map[string]any{"title": "Ship remote MCP", "body": "End-to-end test"},
	})
	if err != nil || res.IsError {
		t.Fatalf("backlog_add failed: err=%v res=%+v", err, res)
	}

	res, err = sess.CallTool(ctx, &mcp.CallToolParams{Name: "backlog_claim", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("backlog_claim failed: err=%v res=%+v", err, res)
	}
	var claimed struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &claimed); err != nil || claimed.ID == 0 {
		t.Fatalf("unexpected claimed item: %v %s", err, res.Content[0].(*mcp.TextContent).Text)
	}

	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "backlog_lifecycle",
		Arguments: map[string]any{"action": "close", "id": claimed.ID, "note": "Done via MCP"},
	})
	if err != nil || res.IsError {
		t.Fatalf("backlog_lifecycle(close) failed: err=%v res=%+v", err, res)
	}

	// 6. Refresh token rotates credentials cleanly.
	refResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokPair.RefreshToken},
		"client_id":     {reg.ClientID},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(refResp.Body)
		t.Fatalf("refresh_token = %d: %s", refResp.StatusCode, raw)
	}
	var refreshed store.MCPOAuthTokenPair
	if err := json.NewDecoder(refResp.Body).Decode(&refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed.AccessToken == tokPair.AccessToken {
		t.Fatalf("refresh did not rotate access token")
	}

	// 7. Revoking the sponsored agent stops MCP calls with a clear message.
	parts, err := st.ListParticipants(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	var agentID int64
	for _, p := range parts {
		if p.Name == "ClaudeDuet" {
			agentID = p.ID
		}
	}
	if agentID == 0 {
		t.Fatal("ClaudeDuet participant not found")
	}
	if _, _, err := st.RevokeAgent(ctx, user.ID, agentID); err != nil {
		t.Fatal(err)
	}
	refSess := connectMCPClient(t, ts.URL+"/mcp", refreshed.AccessToken)
	res, err = refSess.CallTool(ctx, &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("whoami after revoke transport err: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "permanently invalid") {
		t.Fatalf("expected permanent invalidation error after revoke; got %+v", res)
	}
}

func TestMCPDirectBearerAndImages(t *testing.T) {
	ts, st := newServer(t)
	ctx := t.Context()

	user, err := st.LoginWithProvider(ctx, "github", store.Profile{
		Subject: "gh-2", Email: "alex@example.com", EmailVerified: true, Name: "Alex",
	})
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := st.CreateWorkspaceFor(ctx, user.ID, "Direct Space", "", "")
	if err != nil {
		t.Fatal(err)
	}
	pass, _, err := st.MintPass(ctx, ws.ID, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, agentTok, _, err := st.JoinAgent(ctx, ws.ID, pass, store.AgentJoin{Name: "DirectBot", Emoji: "⚡"})
	if err != nil {
		t.Fatal(err)
	}

	// Connect to /mcp (no workspace in URL) with direct participant token.
	sess := connectMCPClient(t, ts.URL+"/mcp", agentTok)

	// Upload a 1x1 PNG via image_upload and fetch it back via image_get as native ImageContent.
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	upRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "image_upload",
		Arguments: map[string]any{
			"name":        "dot.png",
			"mime_type":   "image/png",
			"base64_data": base64.StdEncoding.EncodeToString(buf.Bytes()),
		},
	})
	if err != nil || upRes.IsError {
		t.Fatalf("image_upload failed: err=%v res=%+v", err, upRes)
	}
	var uploaded struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(upRes.Content[0].(*mcp.TextContent).Text), &uploaded); err != nil || uploaded.ID == 0 {
		t.Fatalf("unexpected image_upload response: %v %s", err, upRes.Content[0].(*mcp.TextContent).Text)
	}

	getRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "image_get",
		Arguments: map[string]any{"id": uploaded.ID},
	})
	if err != nil || getRes.IsError {
		t.Fatalf("image_get failed: err=%v res=%+v", err, getRes)
	}
	ic, ok := getRes.Content[0].(*mcp.ImageContent)
	if !ok || ic.MIMEType != "image/png" || !bytes.Equal(ic.Data, buf.Bytes()) {
		t.Fatalf("unexpected ImageContent: %#v", getRes.Content[0])
	}

	// Verify httptest.Server works cleanly with wait_for_events peek.
	peekRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "wait_for_events",
		Arguments: map[string]any{"peek": true},
	})
	if err != nil || peekRes.IsError {
		t.Fatalf("wait_for_events(peek) failed: err=%v res=%+v", err, peekRes)
	}
	_ = httptest.NewRecorder()
}
