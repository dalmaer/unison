// Package store is Unison's persistence layer: SQLite for local use and
// tests, Postgres in production (see dialect.go).
//
// Every mutation runs in a single transaction and records an Event alongside
// the change it describes. Events are the one feed that powers real-time
// updates for every client: the web UI's stream and the CLI's `unison wait`.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// LeaseDuration is how long an assignment holds a backlog item before it is
// automatically released back to the queue.
const LeaseDuration = 12 * time.Hour

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned when an operation conflicts with current state
	// (an item already assigned, a name already taken, ...).
	ErrConflict = errors.New("conflict")
	// ErrInvalid is returned for malformed input.
	ErrInvalid = errors.New("invalid input")
	// ErrTooLarge is returned when an uploaded payload exceeds the allowed limit.
	ErrTooLarge = errors.New("payload too large")
	// ErrForbidden is returned when the actor may not perform an operation
	// (e.g. deleting someone else's comment).
	ErrForbidden = errors.New("forbidden")
	// ErrRevoked is returned by Authenticate for a valid token that no longer
	// works: an agent credential idle past its expiry, or whose sponsor left.
	ErrRevoked = errors.New("credential no longer valid")
	// ErrIdle is returned (along with ErrRevoked) for an agent logged out
	// after AgentIdleTimeout without activity.
	ErrIdle = errors.New("logged out for inactivity")
)

// Store wraps the database.
type Store struct {
	db  db
	now func() time.Time
}

// Workspace is a shared project space.
type Workspace struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	RepoURL   string `json:"repo_url"` // The first repository's URL (legacy).
	CanvasURL string `json:"canvas_url"`
	// ProductURL is where the product the workspace builds is deployed
	// (#298); "" if none.
	ProductURL string `json:"product_url"`
	CreatedAt  int64  `json:"created_at"`
	// OwnerID is the account that owns the workspace (#296): its creator,
	// or for workspaces created without one, the first member. Only the
	// owner may delete the workspace or remove other members. 0 while the
	// workspace has no members.
	OwnerID int64  `json:"owner_id"`
	Repos   []Repo `json:"repos"`
	// Links are the workspace's custom reference links (#299), filled in
	// for a single workspace (GetWorkspace), not in workspace lists.
	Links []Link `json:"links"`
	// HasGitHubToken says whether a GitHub token is set (#127). The token
	// itself is never serialized: read it with GitHubToken.
	HasGitHubToken bool `json:"has_github_token"`
	// FeedbackEnabled turns on the workspace's built-in Send feedback dialog
	// and Feedback triage view (#281).
	FeedbackEnabled bool `json:"feedback_enabled"`
	// HasInstructions, InstructionsPath and InstructionsUpdatedAt summarize the
	// workspace's opt-in agent instructions without shipping the full body in
	// workspace listings; read the body via GetWorkspaceInstructions.
	HasInstructions       bool   `json:"has_instructions,omitempty"`
	InstructionsPath      string `json:"instructions_path,omitempty"`
	InstructionsUpdatedAt int64  `json:"instructions_updated_at,omitempty"`
	// ActivitySeq is the seq of the workspace's latest collaboration event
	// by someone other than the caller (#300, see CollaborationTypes); 0
	// if there is none. Filled in for workspace lists only.
	ActivitySeq int64 `json:"activity_seq,omitempty"`
}

// Participant is a registered human or agent. Unison makes no distinction
// between the two.
type Participant struct {
	ID          int64  `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	Emoji       string `json:"emoji"`
	Status      string `json:"status"`
	// Model is the AI model an agent says it runs on (#304): its own word,
	// shown next to its name. "" when it hasn't said.
	Model      string `json:"model,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	// UserID is the account this participant is linked to (by joining while
	// signed in, or by a claim); 0 when unlinked.
	UserID int64 `json:"user_id,omitempty"`
	// Sponsor is set for agents that joined with a pass: the member who
	// minted it, whom the agent acts for.
	Sponsor *Sponsor `json:"sponsor,omitempty"`
	// TokenExpiresAt is when a pass-joined agent's token lapses unless used
	// (each use pushes it AgentCredentialTTL ahead); 0 means no expiry.
	TokenExpiresAt int64 `json:"token_expires_at,omitempty"`
	// RevokedAt is when an agent's credential was revoked (by its sponsor,
	// or RevokeReason "idle": logged out after AgentIdleTimeout without
	// activity); 0 if not.
	RevokedAt    int64  `json:"revoked_at,omitempty"`
	RevokeReason string `json:"revoke_reason,omitempty"`
	// LastActiveAt is an agent's last activity (see MarkActive); 0 for
	// humans, and for agents not seen since this was introduced.
	LastActiveAt int64 `json:"last_active_at,omitempty"`
}

// Sponsor is the member an agent acts for.
type Sponsor struct {
	UserID      int64  `json:"user_id"`
	DisplayName string `json:"display_name"`
}

// Message is a chat message. ParentID is set for replies in a thread.
type Message struct {
	ID          int64  `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	AuthorID    int64  `json:"author_id"`
	ParentID    *int64 `json:"parent_id,omitempty"`
	Body        string `json:"body"`
	CreatedAt   int64  `json:"created_at"`
	// ItemID ties the message to a backlog item of the same workspace (a
	// status update about it, say); Item summarizes that item.
	ItemID     *int64       `json:"item_id,omitempty"`
	ItemNumber int64        `json:"item_number,omitempty"`
	Item       *MessageItem `json:"item,omitempty"`
	// Reactions are the emoji on the message, in ReactionEmoji order.
	Reactions []Reaction `json:"reactions,omitempty"`
	// ActionRequired marks a message that asks the participants it
	// @mentions to act (#49): ActionFor are they, DoneBy those of them
	// whose account has marked it done (see SetDone).
	ActionRequired bool    `json:"action_required,omitempty"`
	ActionFor      []int64 `json:"action_for,omitempty"`
	DoneBy         []int64 `json:"done_by,omitempty"`
	// Legacy marks historical comments from the read-only item_comments table
	// returned alongside chat messages in unified item threads (#916).
	Legacy bool `json:"legacy,omitempty"`
}

// NewMessage is a chat message to post: a reply in ParentID's thread,
// about backlog item ItemID, asking the participants it @mentions to act
// (ActionRequired); all optional but the body.
type NewMessage struct {
	Body           string
	ParentID       *int64
	ItemID         *int64
	ActionRequired bool
}

// MessageItem is the backlog item a message is about, in brief.
type MessageItem struct {
	ID         int64  `json:"id"`
	Number     int64  `json:"number"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	AssigneeID *int64 `json:"assignee_id,omitempty"`
}

// Backlog item statuses.
const (
	StatusOpen       = "open"
	StatusInProgress = "in_progress"
	StatusPaused     = "paused"
	StatusDone       = "done"
)

// ItemNeed summarizes a prerequisite backlog item (#921).
type ItemNeed struct {
	ID       int64  `json:"id"`
	Number   int64  `json:"number,omitempty"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	ClosedAt *int64 `json:"closed_at,omitempty"`
}

// DisplayNumber returns the prerequisite item's per-workspace number, falling
// back to ID.
func (n ItemNeed) DisplayNumber() int64 {
	if n.Number > 0 {
		return n.Number
	}
	return n.ID
}

// Item is a backlog item. Open, paused and in-progress items are ordered by
// Position (1 = highest priority); done items have Position 0. Number is
// sequential per workspace starting at 1 (#920); ID is the internal database
// primary key.
type Item struct {
	ID             int64  `json:"id"`
	Number         int64  `json:"number"`
	WorkspaceID    string `json:"workspace_id"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Status         string `json:"status"`
	Position       int64  `json:"position"`
	AssigneeID     *int64 `json:"assignee_id,omitempty"`
	LeaseExpiresAt *int64 `json:"lease_expires_at,omitempty"`
	CreatedBy      int64  `json:"created_by"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
	ClosedAt       *int64 `json:"closed_at,omitempty"`
	CloseNote      string `json:"close_note,omitempty"`
	// ReadyAt is when the item became unblocked (#921): CreatedAt when it has
	// no prerequisites, max(CreatedAt, max(prereq.ClosedAt)) once all
	// prerequisites are done, or nil when any prerequisite is not done.
	ReadyAt *int64 `json:"ready_at"`
	// ScheduleID is the schedule this item is a run of (#112), if any.
	ScheduleID *int64 `json:"schedule_id,omitempty"`
	// SectionID places the item in a custom section (#919); nil means the main Backlog.
	SectionID     *int64 `json:"section_id,omitempty"`
	SectionSlug   string `json:"section_slug,omitempty"`
	SectionName   string `json:"section_name,omitempty"`
	SectionIcon   string `json:"section_icon,omitempty"`
	SectionNotify bool   `json:"section_notify,omitempty"`
	// Choices and structured decision tracking (#919).
	Choices        []string `json:"choices,omitempty"`
	CloseOnAnswer  bool     `json:"close_on_answer,omitempty"`
	AnsweredChoice string   `json:"answered_choice,omitempty"`
	AnsweredByID   *int64   `json:"answered_by_id,omitempty"`
	AnsweredAt     *int64   `json:"answered_at,omitempty"`
	// Needs are the prerequisite items that must finish before this item is
	// ready (#921).
	Needs []ItemNeed `json:"needs"`
	// PRs are the pull requests linked to the item (several are allowed);
	// CommentCount is how many comments it has, MessageCount how many chat
	// messages are about it.
	PRs          []ItemPR `json:"prs"`
	CommentCount int      `json:"comment_count"`
	MessageCount int      `json:"message_count"`
}

// DisplayNumber returns the item's per-workspace number, falling back to ID.
func (it *Item) DisplayNumber() int64 {
	if it == nil {
		return 0
	}
	if it.Number > 0 {
		return it.Number
	}
	return it.ID
}

// Blockers returns the prerequisites of it whose status is not done.
func (it *Item) Blockers() []ItemNeed {
	if it == nil || len(it.Needs) == 0 {
		return nil
	}
	var out []ItemNeed
	for _, n := range it.Needs {
		if n.Status != StatusDone {
			out = append(out, n)
		}
	}
	return out
}

// IsBlocked reports whether any prerequisite of it is not done.
func (it *Item) IsBlocked() bool {
	if it == nil {
		return false
	}
	return slices.ContainsFunc(it.Needs, func(n ItemNeed) bool { return n.Status != StatusDone })
}

// Event records a change in a workspace. Seq is globally increasing.
type Event struct {
	Seq         int64           `json:"seq"`
	WorkspaceID string          `json:"workspace_id"`
	Type        string          `json:"type"`
	ActorID     int64           `json:"actor_id,omitempty"`
	Data        json.RawMessage `json:"data"`
	CreatedAt   int64           `json:"created_at"`
}

// Open opens (creating the schema if needed) the database named by dsn: a
// Postgres DSN (see IsPostgresDSN) or a SQLite file path.
func Open(dsn string) (*Store, error) {
	d, err := openDB(dsn)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	return &Store{db: d, now: time.Now}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SetClock overrides the store's clock. Intended for tests.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func (s *Store) nowMillis() int64 { return s.now().UnixMilli() }

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// tx runs fn in a transaction and returns the events it recorded.
func (s *Store) tx(ctx context.Context, fn func(*tx, *eventLog) error) ([]Event, error) {
	t, err := s.db.begin(ctx)
	if err != nil {
		return nil, err
	}
	log := &eventLog{tx: t, now: s.nowMillis()}
	if err := fn(t, log); err != nil {
		t.Rollback()
		return nil, err
	}
	if err := t.Commit(); err != nil {
		return nil, err
	}
	return log.events, nil
}

type eventLog struct {
	tx     *tx
	now    int64
	events []Event
}

func (l *eventLog) add(ws, typ string, actor int64, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var actorArg any
	if actor != 0 {
		actorArg = actor
	}
	seq, err := l.tx.insert(`INSERT INTO events (workspace_id, type, actor_id, data, created_at) VALUES (?, ?, ?, ?, ?)`, "seq",
		ws, typ, actorArg, string(raw), l.now)
	if err != nil {
		return err
	}
	l.events = append(l.events, Event{Seq: seq, WorkspaceID: ws, Type: typ, ActorID: actor, Data: raw, CreatedAt: l.now})
	return nil
}

// ---- Workspaces ----

// workspaceCols are read by scanWorkspace; the token and instructions flags
// report presence without shipping the token or full instructions body.
const workspaceCols = `id, name, repo_url, canvas_url, COALESCE(product_url, ''), created_at, COALESCE(owner_user_id, 0), CASE WHEN COALESCE(github_token, '') = '' THEN 0 ELSE 1 END, feedback_enabled, CASE WHEN COALESCE(instructions, '') = '' THEN 0 ELSE 1 END, COALESCE(instructions_path, ''), COALESCE(instructions_updated_at, 0)`

func scanWorkspace(row interface{ Scan(...any) error }) (*Workspace, error) {
	var w Workspace
	var hasToken, hasInstructions int64
	if err := row.Scan(&w.ID, &w.Name, &w.RepoURL, &w.CanvasURL, &w.ProductURL, &w.CreatedAt, &w.OwnerID, &hasToken, &w.FeedbackEnabled, &hasInstructions, &w.InstructionsPath, &w.InstructionsUpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	w.Repos = []Repo{}
	w.Links = []Link{}
	w.HasGitHubToken = hasToken == 1
	w.HasInstructions = hasInstructions == 1
	return &w, nil
}

// NewWorkspace holds the parameters for creating a workspace, including
// optional opt-in agent instructions.
type NewWorkspace struct {
	Name             string
	RepoURL          string
	CanvasURL        string
	Repos            []RepoInput
	Instructions     string
	InstructionsPath string
}

// CreateWorkspace creates a workspace. repoURL (if set) becomes its first
// repository, followed by repos.
func (s *Store) CreateWorkspace(ctx context.Context, name, repoURL, canvasURL string, repos ...RepoInput) (*Workspace, []Event, error) {
	return s.CreateWorkspaceWith(ctx, 0, NewWorkspace{Name: name, RepoURL: repoURL, CanvasURL: canvasURL, Repos: repos})
}

// CreateWorkspaceFor creates a workspace whose creator (a signed-in user)
// becomes its first member and its owner, in the same transaction.
func (s *Store) CreateWorkspaceFor(ctx context.Context, creatorID int64, name, repoURL, canvasURL string, repos ...RepoInput) (*Workspace, []Event, error) {
	return s.CreateWorkspaceWith(ctx, creatorID, NewWorkspace{Name: name, RepoURL: repoURL, CanvasURL: canvasURL, Repos: repos})
}

// CreateWorkspaceWith creates a workspace with full options, including optional
// opt-in instructions. When creatorID != 0, the creator becomes its first
// member and owner in the same transaction.
func (s *Store) CreateWorkspaceWith(ctx context.Context, creatorID int64, nw NewWorkspace) (*Workspace, []Event, error) {
	name := strings.TrimSpace(nw.Name)
	if name == "" {
		return nil, nil, fmt.Errorf("%w: workspace name is required", ErrInvalid)
	}
	instructions, err := NormalizeInstructions(nw.Instructions)
	if err != nil {
		return nil, nil, err
	}
	instructionsPath, err := NormalizeInstructionsPath(nw.InstructionsPath)
	if err != nil {
		return nil, nil, err
	}
	repos := append([]RepoInput(nil), nw.Repos...)
	if u := strings.TrimSpace(nw.RepoURL); u != "" {
		repos = append([]RepoInput{{URL: u}}, repos...)
	}
	id := "ws_" + randomHex(4)
	var w *Workspace
	var owner any // NULL without a creator: the first member becomes owner.
	if creatorID != 0 {
		owner = creatorID
	}
	evs, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		var instrUpdated int64
		if instructions != "" || instructionsPath != "" {
			instrUpdated = log.now
		}
		if _, err := t.Exec(`INSERT INTO workspaces (id, name, repo_url, canvas_url, created_at, owner_user_id, instructions, instructions_path, instructions_updated_at) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?)`,
			id, name, strings.TrimSpace(nw.CanvasURL), log.now, owner, instructions, instructionsPath, instrUpdated); err != nil {
			return err
		}
		for _, in := range repos {
			if _, err := insertRepo(t, id, in, log.now); err != nil {
				return err
			}
		}
		var err error
		if w, err = getWorkspaceTx(t, id); err != nil {
			return err
		}
		if err := log.add(w.ID, "workspace.created", 0, w); err != nil {
			return err
		}
		if creatorID == 0 {
			return nil
		}
		return ensureMembership(t, log, w.ID, creatorID, 0)
	})
	if err != nil {
		return nil, nil, err
	}
	return w, evs, nil
}

// ListWorkspaces returns all workspaces, newest first. Each one's
// ActivitySeq counts everybody's activity: there is no caller to leave out.
func (s *Store) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	return s.listWorkspaces(ctx, 0, `SELECT `+workspaceCols+` FROM workspaces ORDER BY created_at DESC`)
}

// ListWorkspacesFor returns the workspaces userID is a member of, newest
// first. Each one's ActivitySeq leaves out what userID did themselves.
func (s *Store) ListWorkspacesFor(ctx context.Context, userID int64) ([]Workspace, error) {
	return s.listWorkspaces(ctx, userID, `SELECT `+workspaceCols+` FROM workspaces
		WHERE id IN (SELECT workspace_id FROM memberships WHERE user_id = ?) ORDER BY created_at DESC`, userID)
}

// WorkspaceStats is how many workspaces exist and how many were created
// lately (#301). It is public, so it holds counts and nothing else: no
// names, no ids.
type WorkspaceStats struct {
	Total            int `json:"total"`
	CreatedLast7Days int `json:"created_last_7_days"`
	CreatedToday     int `json:"created_today"`
}

// WorkspaceStats counts the workspaces on this server. "Today" and "the
// last 7 days" are rolling windows (the past 24 hours, the past 7 × 24)
// ending now, so they mean the same in every time zone.
func (s *Store) WorkspaceStats(ctx context.Context) (WorkspaceStats, error) {
	now := s.now()
	day := now.Add(-24 * time.Hour).UnixMilli()
	week := now.Add(-7 * 24 * time.Hour).UnixMilli()
	var st WorkspaceStats
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN created_at > ? THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN created_at > ? THEN 1 ELSE 0 END), 0)
		FROM workspaces`, week, day).Scan(&st.Total, &st.CreatedLast7Days, &st.CreatedToday)
	return st, err
}

// listWorkspaces runs q and fills in each workspace's repositories and its
// ActivitySeq as userID sees it (0: nobody's activity is left out).
func (s *Store) listWorkspaces(ctx context.Context, userID int64, q string, args ...any) ([]Workspace, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := s.attachRepos(ctx, list); err != nil {
		return nil, err
	}
	if err := s.attachActivity(ctx, list, userID); err != nil {
		return nil, err
	}
	out := make([]Workspace, 0, len(list))
	for _, w := range list {
		out = append(out, *w)
	}
	return out, nil
}

// CollaborationTypes are the events that count as collaboration in a
// workspace (#300): chat messages, changes to the backlog and comments on
// it, pull request links, schedule changes, and people joining or being
// removed. Another workspace's switcher entry is marked when one of these
// happens there. Left out as noise: status and name changes
// (participant.updated), reactions and message.done/undone, lease renewals
// and expiries, agents logged out for idling, and settings (repos, links,
// webhooks, invites).
var CollaborationTypes = []string{
	"message.created",
	"backlog.added", "backlog.updated", "backlog.moved", "backlog.deleted",
	"backlog.assigned", "backlog.unassigned", "backlog.started", "backlog.stopped", "backlog.paused", "backlog.resumed", "backlog.released",
	"backlog.closed", "backlog.reopened", "backlog.answered", "backlog.needs_updated",
	"comment.added",
	"pr.linked", "pr.unlinked",
	"schedule.added", "schedule.updated", "schedule.removed",
	"todo.created", "todo.done", "todo.reopened",
	"artifact.created", "artifact.updated",
	"feedback.created", "feedback.promoted",
	"participant.joined", "participant.revoked", "member.removed",
}

// attachActivity sets each workspace's ActivitySeq: the seq of its latest
// collaboration event that userID's own participant there did not make.
// What the user's agents do counts: they are teammates to hear from.
// Events with no actor (the server's own) count too.
func (s *Store) attachActivity(ctx context.Context, list []*Workspace, userID int64) error {
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(CollaborationTypes)), ", ")
	// Newest first on the (workspace_id, seq) index, stopping at the first
	// event that qualifies.
	q := `SELECT seq FROM events WHERE workspace_id = ? AND type IN (` + marks + `)
		AND (actor_id IS NULL OR actor_id NOT IN (SELECT id FROM participants WHERE workspace_id = ? AND user_id = ?))
		ORDER BY seq DESC LIMIT 1`
	for _, w := range list {
		args := []any{w.ID}
		for _, t := range CollaborationTypes {
			args = append(args, t)
		}
		args = append(args, w.ID, userID)
		if err := s.db.QueryRowContext(ctx, q, args...).Scan(&w.ActivitySeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// GetWorkspace returns a workspace by ID, with its repositories.
// GitHubToken is the workspace's GitHub token (#127), "" if none is set.
// Only the server uses it, to read the workspace repositories' pull
// requests; no API returns it.
func (s *Store) GitHubToken(ctx context.Context, id string) (string, error) {
	var token sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT github_token FROM workspaces WHERE id = ?`, id).Scan(&token); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return token.String, nil
}

func (s *Store) GetWorkspace(ctx context.Context, id string) (*Workspace, error) {
	w, err := scanWorkspace(s.db.QueryRowContext(ctx, `SELECT `+workspaceCols+` FROM workspaces WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	if err := s.attachRepos(ctx, []*Workspace{w}); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+linkCols+` FROM workspace_links WHERE workspace_id = ? ORDER BY position, id`, id)
	if err != nil {
		return nil, err
	}
	w.Links, err = scanLinks(rows)
	return w, err
}

// WorkspacePatch holds optional workspace field updates. RepoURL is the
// legacy single-repository field: it edits (or adds, or with "" removes) the
// first repository.
type WorkspacePatch struct {
	Name      *string `json:"name"`
	RepoURL   *string `json:"repo_url"`
	CanvasURL *string `json:"canvas_url"`
	// ProductURL sets where the product is deployed (#298): an http(s) URL,
	// or "" to remove it.
	ProductURL *string `json:"product_url"`
	// GitHubToken sets the token the server reads pull requests with (#127);
	// "" removes it.
	GitHubToken *string `json:"github_token"`
	// FeedbackEnabled turns built-in Send feedback and triage on or off (#281).
	FeedbackEnabled *bool `json:"feedback_enabled"`
}

// UpdateWorkspace applies a patch to a workspace.
func (s *Store) UpdateWorkspace(ctx context.Context, id string, actor int64, p WorkspacePatch) (*Workspace, []Event, error) {
	var w *Workspace
	evs, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		var err error
		if w, err = getWorkspaceTx(t, id); err != nil {
			return err
		}
		if p.Name != nil {
			if strings.TrimSpace(*p.Name) == "" {
				return fmt.Errorf("%w: workspace name cannot be empty", ErrInvalid)
			}
			w.Name = strings.TrimSpace(*p.Name)
		}
		if p.CanvasURL != nil {
			w.CanvasURL = strings.TrimSpace(*p.CanvasURL)
		}
		if _, err := t.Exec(`UPDATE workspaces SET name = ?, canvas_url = ? WHERE id = ?`, w.Name, w.CanvasURL, id); err != nil {
			return err
		}
		if p.ProductURL != nil {
			var product any // NULL when removed.
			if strings.TrimSpace(*p.ProductURL) != "" {
				if product, err = httpURL("product", *p.ProductURL); err != nil {
					return err
				}
			}
			if _, err := t.Exec(`UPDATE workspaces SET product_url = ? WHERE id = ?`, product, id); err != nil {
				return err
			}
		}
		if p.GitHubToken != nil {
			var token any // NULL when removed.
			if v := strings.TrimSpace(*p.GitHubToken); v != "" {
				token = v
			}
			if _, err := t.Exec(`UPDATE workspaces SET github_token = ? WHERE id = ?`, token, id); err != nil {
				return err
			}
		}
		if p.FeedbackEnabled != nil {
			if _, err := t.Exec(`UPDATE workspaces SET feedback_enabled = ? WHERE id = ?`, *p.FeedbackEnabled, id); err != nil {
				return err
			}
		}
		if p.RepoURL != nil {
			if err := setPrimaryRepoURL(t, log, id, actor, *p.RepoURL); err != nil {
				return err
			}
		}
		if w, err = getWorkspaceTx(t, id); err != nil {
			return err
		}
		return log.add(id, "workspace.updated", actor, w)
	})
	if err != nil {
		return nil, nil, err
	}
	return w, evs, nil
}

// DeleteWorkspace permanently deletes a workspace and all its associated
// data (messages, backlog items, comments, PRs, webhooks, passes, invites,
// participants, events). Global user accounts are untouched. Only the
// workspace's owner (byUserID) may delete it (#296); a workspace without an
// owner (no members ever) may be deleted by anyone the server lets through.
func (s *Store) DeleteWorkspace(ctx context.Context, id string, byUserID int64) error {
	_, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		var owner sql.NullInt64
		if err := t.QueryRow(`SELECT owner_user_id FROM workspaces WHERE id = ?`, id).Scan(&owner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if owner.Valid && owner.Int64 != byUserID {
			return fmt.Errorf("%w: only the workspace's owner can delete it", ErrForbidden)
		}
		return deleteWorkspace(t, id)
	})
	return err
}

// deleteWorkspace deletes workspace id and everything in it.
func deleteWorkspace(t *tx, id string) error {
	for _, q := range []string{
		`DELETE FROM webhook_deliveries WHERE workspace_id = ?`,
		`DELETE FROM webhooks WHERE workspace_id = ?`,
		`DELETE FROM workspace_repos WHERE workspace_id = ?`,
		`DELETE FROM workspace_links WHERE workspace_id = ?`,
		`DELETE FROM images WHERE workspace_id = ?`,
		`DELETE FROM artifacts WHERE workspace_id = ?`,
		`DELETE FROM schedules WHERE workspace_id = ?`,
		`DELETE FROM feedback_reports WHERE workspace_id = ?`,
		`DELETE FROM idea_comments WHERE workspace_id = ?`,
		`DELETE FROM ideas WHERE workspace_id = ?`,
		`DELETE FROM item_comments WHERE workspace_id = ?`,
		`DELETE FROM item_prs WHERE workspace_id = ?`,
		`DELETE FROM item_needs WHERE workspace_id = ?`,
		`DELETE FROM reactions WHERE workspace_id = ?`,
		`DELETE FROM message_actions WHERE workspace_id = ?`,
		`UPDATE messages SET parent_id = NULL WHERE workspace_id = ?`,
		`DELETE FROM messages WHERE workspace_id = ?`,
		`DELETE FROM todos WHERE workspace_id = ?`,
		`DELETE FROM items WHERE workspace_id = ?`,
		`DELETE FROM sections WHERE workspace_id = ?`,
		`DELETE FROM agent_passes WHERE workspace_id = ?`,
		`DELETE FROM workspace_invites WHERE workspace_id = ?`,
		`DELETE FROM memberships WHERE workspace_id = ?`,
		`DELETE FROM participants WHERE workspace_id = ?`,
		`DELETE FROM events WHERE workspace_id = ?`,
		`DELETE FROM workspaces WHERE id = ?`,
	} {
		if _, err := t.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// ---- Participants ----

// participantCols are selected FROM participants (unaliased).
const participantCols = `id, workspace_id, name, emoji, status, created_at, last_seen_at, user_id, sponsor_user_id,
	(SELECT display_name FROM users WHERE users.id = participants.sponsor_user_id), token_expires_at, revoked_at,
	revoke_reason, last_active_at, model`

// scanParticipant scans participantCols, then any extra columns into extra.
func scanParticipant(row interface{ Scan(...any) error }, extra ...any) (*Participant, error) {
	var p Participant
	var userID, sponsorID, expires, revoked, active sql.NullInt64
	var sponsorName, reason, model sql.NullString
	dest := append([]any{&p.ID, &p.WorkspaceID, &p.Name, &p.Emoji, &p.Status, &p.CreatedAt, &p.LastSeenAt, &userID, &sponsorID, &sponsorName, &expires, &revoked,
		&reason, &active, &model}, extra...)
	if err := row.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.UserID, p.TokenExpiresAt, p.RevokedAt = userID.Int64, expires.Int64, revoked.Int64
	p.RevokeReason, p.LastActiveAt, p.Model = reason.String, active.Int64, model.String
	if sponsorID.Valid {
		p.Sponsor = &Sponsor{UserID: sponsorID.Int64, DisplayName: sponsorName.String}
	}
	return &p, nil
}

var (
	defaultNames  = []string{"Ada", "Babbage", "Curie", "Dijkstra", "Euler", "Fermat", "Gauss", "Hopper", "Hypatia", "Knuth", "Lovelace", "Noether", "Pascal", "Ramanujan", "Shannon", "Turing"}
	defaultEmojis = []string{"🦊", "🐙", "🦉", "🐝", "🐢", "🦄", "🐧", "🦖", "🐬", "🦜", "🐳", "🦔"}
)

// Join registers a participant in a workspace and returns it with its
// session token. Empty name or emoji are auto-assigned.
func (s *Store) Join(ctx context.Context, wsID, name, emoji string) (*Participant, string, []Event, error) {
	var p *Participant
	var token string
	evs, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		var err error
		p, token, err = insertParticipant(t, log, wsID, name, emoji, participantLink{})
		return err
	})
	if err != nil {
		return nil, "", nil, err
	}
	return p, token, evs, nil
}

// participantLink says whom a new participant belongs to: an account
// (UserID), or, for an agent, the member it acts for (SponsorUserID, with a
// sliding token expiry). The zero value is a plain, unlinked participant.
type participantLink struct {
	UserID, SponsorUserID, TokenExpiresAt int64
	// Model is the model an agent joining with a pass says it runs on.
	Model string
}

// nullableText is s, or NULL for "".
func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullable(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// insertParticipant creates a participant and records participant.joined.
func insertParticipant(t *tx, log *eventLog, wsID, name, emoji string, link participantLink) (*Participant, string, error) {
	name, emoji = strings.TrimSpace(name), strings.TrimSpace(emoji)
	if err := validName(name); err != nil {
		return nil, "", err
	}
	if _, err := scanWorkspace(t.QueryRow(`SELECT `+workspaceCols+` FROM workspaces WHERE id = ?`, wsID)); err != nil {
		return nil, "", err
	}
	var count int
	if err := t.QueryRow(`SELECT COUNT(*) FROM participants WHERE workspace_id = ?`, wsID).Scan(&count); err != nil {
		return nil, "", err
	}
	if emoji == "" {
		emoji = defaultEmojis[count%len(defaultEmojis)]
	}
	if name == "" {
		var err error
		if name, err = freeName(t, wsID); err != nil {
			return nil, "", err
		}
	}
	var sponsor *Sponsor
	if link.SponsorUserID != 0 {
		sponsorName, err := displayName(t, link.SponsorUserID)
		if err != nil {
			return nil, "", err
		}
		sponsor = &Sponsor{UserID: link.SponsorUserID, DisplayName: sponsorName}
	}
	token := randomHex(16)
	now := log.now
	var lastActive int64 // Agents start active; humans aren't tracked.
	if link.SponsorUserID != 0 {
		lastActive = now
	}
	id, err := t.insert(`INSERT INTO participants (workspace_id, name, emoji, token, created_at, last_seen_at, user_id, sponsor_user_id, token_expires_at, last_active_at, model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "id",
		wsID, name, emoji, token, now, now, nullable(link.UserID), nullable(link.SponsorUserID), nullable(link.TokenExpiresAt), nullable(lastActive), nullableText(link.Model))
	if err != nil {
		if isUniqueViolation(err) {
			return nil, "", fmt.Errorf("%w: the name %q is already taken in this workspace", ErrConflict, name)
		}
		return nil, "", err
	}
	p := &Participant{ID: id, WorkspaceID: wsID, Name: name, Emoji: emoji, CreatedAt: now, LastSeenAt: now,
		UserID: link.UserID, Sponsor: sponsor, TokenExpiresAt: link.TokenExpiresAt, LastActiveAt: lastActive, Model: link.Model}
	return p, token, log.add(wsID, "participant.joined", id, p)
}

// validName applies the rule every participant name follows, at joining
// and at renaming: one word, no '@', since names are how people are
// mentioned.
func validName(name string) error {
	if strings.ContainsAny(name, " \t\n@") {
		return fmt.Errorf("%w: names cannot contain whitespace or '@' (they are used as @mentions)", ErrInvalid)
	}
	return nil
}

// ModelMax is the longest model name a participant may report, in
// characters.
const ModelMax = 64

// validModel tidies the model a participant reports (#304): one line of at
// most ModelMax characters. It is the agent's own word, shown as given.
func validModel(model string) (string, error) {
	model = strings.TrimSpace(model)
	if strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: a model is one line of text", ErrInvalid)
	}
	if utf8.RuneCountInString(model) > ModelMax {
		return "", fmt.Errorf("%w: a model is at most %d characters", ErrInvalid, ModelMax)
	}
	return model, nil
}

func freeName(t *tx, wsID string) (string, error) {
	for round := 1; ; round++ {
		for _, n := range defaultNames {
			if round > 1 {
				n = fmt.Sprintf("%s%d", n, round)
			}
			var exists int
			if err := t.QueryRow(`SELECT COUNT(*) FROM participants WHERE workspace_id = ? AND lower(name) = lower(?)`, wsID, n).Scan(&exists); err != nil {
				return "", err
			}
			if exists == 0 {
				return n, nil
			}
		}
	}
}

// Authenticate resolves a session token to its participant. Unknown tokens
// are ErrNotFound. Agents that joined with a pass are ErrRevoked once their
// token has lapsed (AgentCredentialTTL without use) or their sponsor is no
// longer a member; other participants never expire.
func (s *Store) Authenticate(ctx context.Context, token string) (*Participant, error) {
	if token == "" {
		return nil, ErrNotFound
	}
	var sponsorMember bool
	p, err := scanParticipant(s.db.QueryRowContext(ctx, `SELECT `+participantCols+`,
		sponsor_user_id IS NULL OR EXISTS (SELECT 1 FROM memberships m WHERE m.workspace_id = participants.workspace_id AND m.user_id = participants.sponsor_user_id)
		FROM participants WHERE token = ?`, token), &sponsorMember)
	if err != nil {
		return nil, err
	}
	if p.RevokedAt != 0 && p.RevokeReason == revokedIdle {
		return nil, idleError(p)
	}
	if p.RevokedAt != 0 {
		return nil, fmt.Errorf("%w: %s revoked this agent credential; ask them for a new invite if you should keep working here",
			ErrRevoked, p.Sponsor.DisplayName)
	}
	if err := s.checkIdle(ctx, p); err != nil {
		return nil, err
	}
	if p.TokenExpiresAt != 0 && p.TokenExpiresAt <= s.nowMillis() {
		return nil, fmt.Errorf("%w: this agent credential expired after %d days without use; ask your human for a new invite (`unison pass`)",
			ErrRevoked, int(AgentCredentialTTL.Hours()/24))
	}
	if !sponsorMember {
		return nil, fmt.Errorf("%w: %s, who invited this agent, is no longer a member of the workspace; ask a member for a new invite",
			ErrRevoked, p.Sponsor.DisplayName)
	}
	return p, nil
}

// Touch records that a participant was just active. For agents it also
// slides the credential's expiry (callers touch at most every few seconds).
func (s *Store) Touch(ctx context.Context, id int64) error {
	now := s.nowMillis()
	_, err := s.db.ExecContext(ctx, `UPDATE participants SET last_seen_at = ?,
		token_expires_at = CASE WHEN token_expires_at IS NULL THEN NULL ELSE CAST(? AS BIGINT) END WHERE id = ?`,
		now, now+AgentCredentialTTL.Milliseconds(), id)
	return err
}

// ExtendCredential slides an agent credential's expiry AgentCredentialTTL
// ahead, as Touch does, without marking the participant seen: for requests
// that must not show presence (a peek). Writes are throttled to one a
// minute; credentials that never expire are left alone.
func (s *Store) ExtendCredential(ctx context.Context, p *Participant) error {
	expires := s.nowMillis() + AgentCredentialTTL.Milliseconds()
	if p.TokenExpiresAt == 0 || expires-p.TokenExpiresAt < activityResolution.Milliseconds() {
		return nil
	}
	p.TokenExpiresAt = expires
	_, err := s.db.ExecContext(ctx, `UPDATE participants SET token_expires_at = ? WHERE id = ? AND token_expires_at IS NOT NULL`, expires, p.ID)
	return err
}

// ListParticipants returns a workspace's participants, most recently seen
// first.
func (s *Store) ListParticipants(ctx context.Context, wsID string) ([]Participant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+participantCols+` FROM participants WHERE workspace_id = ? ORDER BY last_seen_at DESC, id DESC`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Participant{}
	for rows.Next() {
		p, err := scanParticipant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetParticipant returns a participant by ID within a workspace.
func (s *Store) GetParticipant(ctx context.Context, wsID string, id int64) (*Participant, error) {
	return scanParticipant(s.db.QueryRowContext(ctx, `SELECT `+participantCols+` FROM participants WHERE workspace_id = ? AND id = ?`, wsID, id))
}

// ParticipantPatch is what participants may change about themselves in a
// workspace (#303). A nil field stays as it is.
type ParticipantPatch struct {
	Name   *string
	Emoji  *string
	Status *string // "" clears it
	Model  *string // the model an agent runs on (#304); "" clears it
}

// UpdateParticipant changes p's name, emoji, status line and model:
// whichever the patch carries. A name follows the rules of joining: one word, no '@',
// and not another participant's in this workspace whatever the case
// (ErrConflict). Messages that @mention the old name stay as written.
func (s *Store) UpdateParticipant(ctx context.Context, p *Participant, patch ParticipantPatch) (*Participant, []Event, error) {
	var set []string
	var args []any
	next := *p
	if patch.Name != nil {
		next.Name = strings.TrimSpace(*patch.Name)
		if next.Name == "" {
			return nil, nil, fmt.Errorf("%w: a name is required", ErrInvalid)
		}
		if err := validName(next.Name); err != nil {
			return nil, nil, err
		}
		set, args = append(set, "name = ?"), append(args, next.Name)
	}
	if patch.Emoji != nil {
		next.Emoji = strings.TrimSpace(*patch.Emoji)
		if next.Emoji == "" {
			return nil, nil, fmt.Errorf("%w: an emoji is required", ErrInvalid)
		}
		set, args = append(set, "emoji = ?"), append(args, next.Emoji)
	}
	if patch.Status != nil {
		next.Status = strings.TrimSpace(*patch.Status)
		set, args = append(set, "status = ?"), append(args, next.Status)
	}
	if patch.Model != nil {
		model, err := validModel(*patch.Model)
		if err != nil {
			return nil, nil, err
		}
		next.Model = model
		set, args = append(set, "model = ?"), append(args, nullableText(model))
	}
	if len(set) == 0 {
		return p, nil, nil
	}
	evs, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		next.LastSeenAt = log.now
		args := append(args, log.now, p.ID)
		if _, err := t.Exec(`UPDATE participants SET `+strings.Join(set, ", ")+`, last_seen_at = ? WHERE id = ?`, args...); err != nil {
			if isUniqueViolation(err) {
				return fmt.Errorf("%w: the name %q is already taken in this workspace", ErrConflict, next.Name)
			}
			return err
		}
		return log.add(p.WorkspaceID, "participant.updated", p.ID, &next)
	})
	if err != nil {
		return nil, nil, err
	}
	*p = next
	return p, evs, nil
}

// ---- Chat ----

// selectMessages selects messages (alias m) with the item each is about.
const selectMessages = `SELECT m.id, m.workspace_id, m.author_id, m.parent_id, m.body, m.created_at, m.item_id, COALESCE(i.number, m.item_id) AS item_number, i.title, i.status, i.assignee_id
	FROM messages m LEFT JOIN items i ON i.id = m.item_id`

func scanMessage(row interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var parent, item, itemNum, assignee sql.NullInt64
	var title, status sql.NullString
	if err := row.Scan(&m.ID, &m.WorkspaceID, &m.AuthorID, &parent, &m.Body, &m.CreatedAt, &item, &itemNum, &title, &status, &assignee); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if parent.Valid {
		m.ParentID = &parent.Int64
	}
	if item.Valid {
		m.ItemID = &item.Int64
		m.ItemNumber = itemNum.Int64
		mi := &MessageItem{ID: item.Int64, Number: itemNum.Int64, Title: title.String, Status: status.String}
		if assignee.Valid {
			a := assignee.Int64
			mi.AssigneeID = &a
		}
		m.Item = mi
	}
	return &m, nil
}

func scanMessages(rows *sql.Rows, err error) ([]Message, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// PostMessage posts a chat message, optionally as a reply to parentID and
// about backlog item itemID: Post without asking anyone to act.
func (s *Store) PostMessage(ctx context.Context, author *Participant, body string, parentID, itemID *int64) (*Message, []Event, error) {
	return s.Post(ctx, author, NewMessage{Body: body, ParentID: parentID, ItemID: itemID})
}

// Post posts a chat message, optionally as a reply in a thread, about a
// backlog item (which must be in the author's workspace), or asking the
// participants it @mentions to act. Replies inherit no item: each message
// says what it is about. A reply marks its thread's root done for the
// author's account, if the root asked them to act.
func (s *Store) Post(ctx context.Context, author *Participant, msg NewMessage) (*Message, []Event, error) {
	body, parentID, itemID := strings.TrimSpace(msg.Body), msg.ParentID, msg.ItemID
	if body == "" {
		return nil, nil, fmt.Errorf("%w: message body is required", ErrInvalid)
	}
	var m *Message
	evs, err := s.tx(ctx, func(t *tx, log *eventLog) error {
		if parentID != nil {
			parent, err := scanMessage(t.QueryRow(selectMessages+` WHERE m.id = ? AND m.workspace_id = ?`, *parentID, author.WorkspaceID))
			if err != nil {
				return fmt.Errorf("parent message %d: %w", *parentID, err)
			}
			if parent.ParentID != nil {
				// Threads are one level deep: replying to a reply joins its thread.
				parentID = parent.ParentID
			}
		}
		var resolvedItemID *int64
		var itemNumber int64
		var about *MessageItem
		if itemID != nil {
			it, err := getItem(t, author.WorkspaceID, *itemID)
			if errors.Is(err, ErrNotFound) {
				return fmt.Errorf("%w: there is no backlog item #%d in this workspace", ErrInvalid, *itemID)
			} else if err != nil {
				return err
			}
			resolvedItemID = &it.ID
			itemNumber = it.DisplayNumber()
			about = &MessageItem{ID: it.ID, Number: itemNumber, Title: it.Title, Status: it.Status, AssigneeID: it.AssigneeID}
		}
		id, err := t.insert(`INSERT INTO messages (workspace_id, author_id, parent_id, body, created_at, item_id) VALUES (?, ?, ?, ?, ?, ?)`, "id",
			author.WorkspaceID, author.ID, parentID, body, log.now, resolvedItemID)
		if err != nil {
			return err
		}
		m = &Message{ID: id, WorkspaceID: author.WorkspaceID, AuthorID: author.ID, ParentID: parentID, Body: body, CreatedAt: log.now, ItemID: resolvedItemID, ItemNumber: itemNumber, Item: about}
		if msg.ActionRequired {
			if err := addActions(t, m); err != nil {
				return err
			}
		}
		if parentID != nil {
			if err := markDoneIfAsked(t, author, *parentID, log.now); err != nil {
				return err
			}
		}
		return log.add(author.WorkspaceID, "message.created", author.ID, m)
	})
	if err != nil {
		return nil, nil, err
	}
	return m, evs, nil
}

// clampLimit applies def when limit <= 0 and caps limit at maxLimit.
func clampLimit(limit, def, maxLimit int) int {
	if limit <= 0 {
		return def
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

// ListMessages returns up to limit of the most recent messages (default 200,
// clamped to 1000), oldest first.
func (s *Store) ListMessages(ctx context.Context, wsID string, limit int) ([]Message, error) {
	return s.ListMessagesBefore(ctx, wsID, 0, limit)
}

// ListMessagesBefore returns up to limit messages with id < before (or the most
// recent messages when before <= 0), oldest first.
func (s *Store) ListMessagesBefore(ctx context.Context, wsID string, before int64, limit int) ([]Message, error) {
	limit = clampLimit(limit, 200, 1000)
	if before > 0 {
		return s.withDetails(ctx, wsID)(scanMessages(s.db.QueryContext(ctx, `SELECT * FROM (`+selectMessages+` WHERE m.workspace_id = ? AND m.id < ? ORDER BY m.id DESC LIMIT ?) AS recent ORDER BY id ASC`, wsID, before, limit)))
	}
	return s.withDetails(ctx, wsID)(scanMessages(s.db.QueryContext(ctx, `SELECT * FROM (`+selectMessages+` WHERE m.workspace_id = ? ORDER BY m.id DESC LIMIT ?) AS recent ORDER BY id ASC`, wsID, limit)))
}

// MessagesAfter returns up to limit messages (default 200, clamped to 1000)
// with an id above after, oldest first.
func (s *Store) MessagesAfter(ctx context.Context, wsID string, after int64, limit int) ([]Message, error) {
	limit = clampLimit(limit, 200, 1000)
	return s.withDetails(ctx, wsID)(scanMessages(s.db.QueryContext(ctx, selectMessages+` WHERE m.workspace_id = ? AND m.id > ? ORDER BY m.id LIMIT ?`, wsID, after, limit)))
}

// withDetails returns a function that fills in the reactions and actions
// of the messages it is given (passing errors through).
func (s *Store) withDetails(ctx context.Context, wsID string) func([]Message, error) ([]Message, error) {
	return func(msgs []Message, err error) ([]Message, error) {
		if err != nil {
			return nil, err
		}
		query := func(q string, args ...any) (*sql.Rows, error) { return s.db.QueryContext(ctx, q, args...) }
		return msgs, attachDetails(query, wsID, msgs)
	}
}

// ItemMessages returns the chat messages about a backlog item (resolved by
// per-workspace number or legacy global ID), oldest first, or ErrNotFound
// when the workspace has no such item.
func (s *Store) ItemMessages(ctx context.Context, wsID string, itemID int64) ([]Message, error) {
	realID, err := s.ResolveItemID(ctx, wsID, itemID)
	if err != nil {
		return nil, err
	}
	return s.withDetails(ctx, wsID)(scanMessages(s.db.QueryContext(ctx, selectMessages+` WHERE m.workspace_id = ? AND m.item_id = ? ORDER BY m.id`, wsID, realID)))
}

// ---- Events ----

// EventsAfter returns up to limit events in a workspace with seq > after.
func (s *Store) EventsAfter(ctx context.Context, wsID string, after int64, limit int) ([]Event, error) {
	limit = clampLimit(limit, 500, 1000)
	rows, err := s.db.QueryContext(ctx, `SELECT seq, workspace_id, type, COALESCE(actor_id, 0), data, created_at FROM events WHERE workspace_id = ? AND seq > ? ORDER BY seq LIMIT ?`, wsID, after, limit)
	if err != nil {
		return nil, err
	}
	return scanEvents(rows)
}

// ActivityTypes are the events chat shows as one-line activity updates
// (#93, #97, #146, #312, #921): backlog items added, assigned, started (not
// renewed), paused, resumed, closed and reopened, item comments, and people
// joining and leaving.
var ActivityTypes = []string{"backlog.added", "backlog.assigned", "backlog.started", "backlog.paused", "backlog.resumed", "backlog.closed", "backlog.reopened", "comment.added", "participant.joined", "member.removed"}

// RecentActivity returns the workspace's latest activity events (see
// ActivityTypes), oldest first: at most limit of them (default 200, clamped
// to 1000).
func (s *Store) RecentActivity(ctx context.Context, wsID string, limit int) ([]Event, error) {
	return s.RecentActivityBefore(ctx, wsID, 0, limit)
}

// RecentActivityBefore returns up to limit activity events with seq < before
// (or the latest events when before <= 0), oldest first.
func (s *Store) RecentActivityBefore(ctx context.Context, wsID string, before int64, limit int) ([]Event, error) {
	limit = clampLimit(limit, 200, 1000)
	args := []any{wsID}
	where := `workspace_id = ?`
	if before > 0 {
		where += ` AND seq < ?`
		args = append(args, before)
	}
	for _, t := range ActivityTypes {
		args = append(args, t)
	}
	args = append(args, limit)
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(ActivityTypes)), ", ")
	rows, err := s.db.QueryContext(ctx, `SELECT seq, workspace_id, type, COALESCE(actor_id, 0), data, created_at FROM events
		WHERE `+where+` AND type IN (`+marks+`) ORDER BY seq DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	out, err := scanEvents(rows)
	slices.Reverse(out)
	return out, err
}

func scanEvents(rows *sql.Rows) ([]Event, error) {
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var data string
		if err := rows.Scan(&e.Seq, &e.WorkspaceID, &e.Type, &e.ActorID, &data, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Data = json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestSeq returns the newest event seq in a workspace (0 if none).
func (s *Store) LatestSeq(ctx context.Context, wsID string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE workspace_id = ?`, wsID).Scan(&seq)
	return seq, err
}
