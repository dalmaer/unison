package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// OAuth 2.1 tokens and codes for remote MCP clients (RFC 9728 / RFC 8414 /
// RFC 7591 + PKCE S256). Access tokens carry the MCPOAuthTokenPrefix so the
// MCP HTTP handler can distinguish them from direct participant tokens and
// `us_` user session tokens.
const (
	MCPOAuthTokenPrefix   = "umcp_"
	MCPOAuthRefreshPrefix = "umcr_"
	MCPOAuthCodePrefix    = "umcc_"
	MCPOAuthClientPrefix  = "umcl_"

	MCPOAuthCodeTTL  = 10 * time.Minute
	MCPOAuthTokenTTL = 24 * time.Hour
)

// MCPOAuthClient is a dynamically registered OAuth 2.1 client (RFC 7591).
type MCPOAuthClient struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
	CreatedAt    int64    `json:"created_at"`
}

// MCPOAuthCodeInput describes an approved authorization code grant.
type MCPOAuthCodeInput struct {
	ClientID      string
	UserID        int64
	WorkspaceID   string // Optional: when set, mints a sponsored agent in this workspace.
	AgentName     string
	AgentEmoji    string
	RedirectURI   string
	CodeChallenge string // Required: PKCE S256 challenge.
}

// MCPOAuthTokenPair is returned by POST /oauth/token.
type MCPOAuthTokenPair struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	WorkspaceID  string `json:"workspace_id,omitempty"`
}

// MCPOAuthGrant is the resolved identity behind a valid `umcp_` access token.
type MCPOAuthGrant struct {
	UserID        int64
	WorkspaceID   string
	ParticipantID int64
	BearerToken   string // Underlying participant token or `us_` user session token.
}

func validOAuthRedirectURI(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		return host == "localhost" || host == "127.0.0.1" || host == "::1"
	}
	return false
}

// RegisterMCPOAuthClient registers an OAuth 2.1 client via RFC 7591 DCR.
func (s *Store) RegisterMCPOAuthClient(ctx context.Context, name string, redirectURIs []string) (*MCPOAuthClient, error) {
	if len(redirectURIs) == 0 {
		return nil, fmt.Errorf("%w: at least one redirect_uri is required", ErrInvalid)
	}
	clean := make([]string, 0, len(redirectURIs))
	for _, raw := range redirectURIs {
		raw = strings.TrimSpace(raw)
		if !validOAuthRedirectURI(raw) {
			return nil, fmt.Errorf("%w: invalid redirect_uri %q (must be https:// or http://localhost)", ErrInvalid, raw)
		}
		if !slices.Contains(clean, raw) {
			clean = append(clean, raw)
		}
	}
	rawURIs, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	client := &MCPOAuthClient{
		ClientID:     randomToken(MCPOAuthClientPrefix, 18),
		ClientName:   strings.TrimSpace(name),
		RedirectURIs: clean,
		CreatedAt:    s.now().UnixMilli(),
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO mcp_oauth_clients (client_id, client_name, redirect_uris, created_at) VALUES (?, ?, ?, ?)`,
		client.ClientID, client.ClientName, string(rawURIs), client.CreatedAt); err != nil {
		return nil, err
	}
	return client, nil
}

// GetMCPOAuthClient loads a registered OAuth client by ID.
func (s *Store) GetMCPOAuthClient(ctx context.Context, clientID string) (*MCPOAuthClient, error) {
	var c MCPOAuthClient
	var rawURIs string
	err := s.db.QueryRowContext(ctx,
		`SELECT client_id, client_name, redirect_uris, created_at FROM mcp_oauth_clients WHERE client_id = ?`,
		clientID).Scan(&c.ClientID, &c.ClientName, &rawURIs, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(rawURIs), &c.RedirectURIs); err != nil {
		return nil, err
	}
	return &c, nil
}

// CreateMCPOAuthCode stores a single-use authorization code bound to PKCE.
func (s *Store) CreateMCPOAuthCode(ctx context.Context, in MCPOAuthCodeInput) (string, error) {
	if in.ClientID == "" || in.UserID == 0 || in.RedirectURI == "" || in.CodeChallenge == "" {
		return "", fmt.Errorf("%w: client_id, user_id, redirect_uri, and code_challenge are required", ErrInvalid)
	}
	client, err := s.GetMCPOAuthClient(ctx, in.ClientID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(client.RedirectURIs, in.RedirectURI) {
		return "", fmt.Errorf("%w: redirect_uri not registered for client", ErrInvalid)
	}
	if in.WorkspaceID != "" {
		ok, err := s.IsMember(ctx, in.WorkspaceID, in.UserID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: you are not a member of workspace %s", ErrForbidden, in.WorkspaceID)
		}
	}
	code := randomToken(MCPOAuthCodePrefix, 24)
	now := s.now().UnixMilli()
	expires := now + MCPOAuthCodeTTL.Milliseconds()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO mcp_oauth_codes (code_hash, client_id, user_id, workspace_id, agent_name, agent_emoji, redirect_uri, code_challenge, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		HashToken(code), in.ClientID, in.UserID, strings.TrimSpace(in.WorkspaceID),
		strings.TrimSpace(in.AgentName), strings.TrimSpace(in.AgentEmoji),
		in.RedirectURI, in.CodeChallenge, expires); err != nil {
		return "", err
	}
	return code, nil
}

func verifyPKCE(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// ExchangeMCPOAuthCode exchanges a single-use PKCE authorization code for an
// access/refresh token pair. When the code is scoped to a workspace, it joins
// a sponsored agent participant for the approving user; otherwise it creates a
// user session token so the client can work across the user's workspaces.
func (s *Store) ExchangeMCPOAuthCode(ctx context.Context, code, clientID, redirectURI, codeVerifier string) (*MCPOAuthTokenPair, []Event, error) {
	var (
		storedClient, wsID, agentName, agentEmoji, storedRedirect, challenge string
		userID, expires                                                      int64
		usedAt                                                               sql.NullInt64
	)
	now := s.now().UnixMilli()
	_, err := s.tx(ctx, func(t *tx, _ *eventLog) error {
		err := t.QueryRow(
			`SELECT client_id, user_id, workspace_id, agent_name, agent_emoji, redirect_uri, code_challenge, expires_at, used_at FROM mcp_oauth_codes WHERE code_hash = ?`,
			HashToken(code)).Scan(&storedClient, &userID, &wsID, &agentName, &agentEmoji, &storedRedirect, &challenge, &expires, &usedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: invalid authorization code", ErrForbidden)
		case err != nil:
			return err
		case usedAt.Valid:
			return fmt.Errorf("%w: authorization code already used", ErrForbidden)
		case expires <= now:
			return fmt.Errorf("%w: authorization code expired", ErrForbidden)
		case storedClient != clientID || storedRedirect != redirectURI:
			return fmt.Errorf("%w: client_id or redirect_uri mismatch", ErrForbidden)
		case !verifyPKCE(codeVerifier, challenge):
			return fmt.Errorf("%w: invalid PKCE code_verifier", ErrForbidden)
		}
		_, err = t.Exec(`UPDATE mcp_oauth_codes SET used_at = ? WHERE code_hash = ?`, now, HashToken(code))
		return err
	})
	if err != nil {
		return nil, nil, err
	}

	var (
		participantID sql.NullInt64
		agentToken    string
		userToken     string
		evs           []Event
	)
	if wsID != "" {
		pass, _, err := s.MintPass(ctx, wsID, userID)
		if err != nil {
			return nil, nil, err
		}
		p, tok, joinEvs, err := s.JoinAgent(ctx, wsID, pass, AgentJoin{Name: agentName, Emoji: agentEmoji})
		if err != nil {
			return nil, nil, err
		}
		participantID = sql.NullInt64{Int64: p.ID, Valid: true}
		agentToken = tok
		evs = joinEvs
	} else {
		label := "MCP"
		if c, err := s.GetMCPOAuthClient(ctx, clientID); err == nil && c.ClientName != "" {
			label = "MCP: " + c.ClientName
		}
		tok, _, err := s.CreateSession(ctx, userID, SessionCLI, label)
		if err != nil {
			return nil, nil, err
		}
		userToken = tok
	}

	accessTok := randomToken(MCPOAuthTokenPrefix, 32)
	refreshTok := randomToken(MCPOAuthRefreshPrefix, 32)
	tokExpires := now + MCPOAuthTokenTTL.Milliseconds()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO mcp_oauth_tokens (token_hash, refresh_hash, client_id, user_id, workspace_id, participant_id, agent_token, user_token, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		HashToken(accessTok), HashToken(refreshTok), clientID, userID, wsID, participantID, agentToken, userToken, tokExpires, now); err != nil {
		return nil, evs, err
	}
	return &MCPOAuthTokenPair{
		AccessToken:  accessTok,
		TokenType:    "Bearer",
		ExpiresIn:    int64(MCPOAuthTokenTTL / time.Second),
		RefreshToken: refreshTok,
		WorkspaceID:  wsID,
	}, evs, nil
}

// RefreshMCPOAuthToken rotates an OAuth access/refresh token pair.
func (s *Store) RefreshMCPOAuthToken(ctx context.Context, refreshToken, clientID string) (*MCPOAuthTokenPair, error) {
	now := s.now().UnixMilli()
	var (
		oldHash, storedClient, wsID string
		revokedAt                   sql.NullInt64
	)
	newAccess := randomToken(MCPOAuthTokenPrefix, 32)
	newRefresh := randomToken(MCPOAuthRefreshPrefix, 32)
	newExpires := now + MCPOAuthTokenTTL.Milliseconds()
	_, err := s.tx(ctx, func(t *tx, _ *eventLog) error {
		err := t.QueryRow(
			`SELECT token_hash, client_id, workspace_id, revoked_at FROM mcp_oauth_tokens WHERE refresh_hash = ?`,
			HashToken(refreshToken)).Scan(&oldHash, &storedClient, &wsID, &revokedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: invalid refresh token", ErrForbidden)
		case err != nil:
			return err
		case revokedAt.Valid:
			return fmt.Errorf("%w: refresh token revoked", ErrRevoked)
		case clientID != "" && storedClient != clientID:
			return fmt.Errorf("%w: client_id mismatch", ErrForbidden)
		}
		_, err = t.Exec(
			`UPDATE mcp_oauth_tokens SET token_hash = ?, refresh_hash = ?, expires_at = ? WHERE token_hash = ?`,
			HashToken(newAccess), HashToken(newRefresh), newExpires, oldHash)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &MCPOAuthTokenPair{
		AccessToken:  newAccess,
		TokenType:    "Bearer",
		ExpiresIn:    int64(MCPOAuthTokenTTL / time.Second),
		RefreshToken: newRefresh,
		WorkspaceID:  wsID,
	}, nil
}

// ResolveMCPOAuthToken looks up a `umcp_` access token and returns its
// underlying Unison bearer credential (sponsored agent token or user session).
func (s *Store) ResolveMCPOAuthToken(ctx context.Context, accessToken string) (*MCPOAuthGrant, error) {
	var (
		userID, expires             int64
		wsID, agentToken, userToken string
		participantID, revokedAt    sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, workspace_id, participant_id, agent_token, user_token, expires_at, revoked_at FROM mcp_oauth_tokens WHERE token_hash = ?`,
		HashToken(accessToken)).Scan(&userID, &wsID, &participantID, &agentToken, &userToken, &expires, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if revokedAt.Valid {
		return nil, ErrRevoked
	}
	if expires <= s.now().UnixMilli() {
		return nil, fmt.Errorf("%w: OAuth access token expired", ErrRevoked)
	}
	bearer := userToken
	if agentToken != "" {
		bearer = agentToken
	}
	if bearer == "" {
		return nil, ErrNotFound
	}
	return &MCPOAuthGrant{
		UserID:        userID,
		WorkspaceID:   wsID,
		ParticipantID: participantID.Int64,
		BearerToken:   bearer,
	}, nil
}
