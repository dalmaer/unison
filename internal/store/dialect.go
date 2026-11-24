package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // Registers the "pgx" database/sql driver.
	_ "modernc.org/sqlite"             // Registers the pure-Go "sqlite" driver.
)

// The store speaks two SQL dialects: SQLite (local development and tests)
// and Postgres (production). Queries are written once with `?` placeholders
// in the common subset of both; this file holds everything that differs.

// writeLockKey is the Postgres advisory lock every write transaction takes.
// It serializes writers exactly like SQLite's single connection does, which
// keeps the atomic claim, position renumbering, unique-name allocation and
// event ordering (seq commits in order, so `seq > after` never skips one)
// correct without per-operation locking. Unison's write volume is tiny.
const writeLockKey = 0x756e69736f6e // "unison"

// IsPostgresDSN reports whether dsn selects Postgres: a postgres:// or
// postgresql:// URL, or a key=value DSN with a host. Anything else is a
// SQLite path.
func IsPostgresDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") ||
		(strings.Contains(dsn, "=") && strings.Contains(dsn, "host="))
}

// db and tx wrap database/sql so call sites keep `?` placeholders; on
// Postgres they are rewritten to $1, $2, ...
type db struct {
	*sql.DB
	pg bool
}

func (d db) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return d.DB.ExecContext(ctx, rebind(d.pg, q), args...)
}

func (d db) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return d.DB.QueryContext(ctx, rebind(d.pg, q), args...)
}

func (d db) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return d.DB.QueryRowContext(ctx, rebind(d.pg, q), args...)
}

type tx struct {
	*sql.Tx
	pg bool
}

func (t *tx) Exec(q string, args ...any) (sql.Result, error) {
	return t.Tx.Exec(rebind(t.pg, q), args...)
}

func (t *tx) Query(q string, args ...any) (*sql.Rows, error) {
	return t.Tx.Query(rebind(t.pg, q), args...)
}

func (t *tx) QueryRow(q string, args ...any) *sql.Row { return t.Tx.QueryRow(rebind(t.pg, q), args...) }

// insert runs an INSERT and returns the generated key column (RETURNING is
// supported by both Postgres and SQLite >= 3.35).
func (t *tx) insert(q, key string, args ...any) (int64, error) {
	var id int64
	err := t.QueryRow(q+" RETURNING "+key, args...).Scan(&id)
	return id, err
}

// rebind rewrites `?` placeholders to Postgres's $n. Queries never contain a
// literal question mark.
func rebind(pg bool, q string) string {
	if !pg || !strings.Contains(q, "?") {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isUniqueViolation reports whether err is a unique-constraint failure.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "UNIQUE")
}

// Cloud SQL's smallest tier (db-f1-micro) allows ~22 non-superuser connections;
// capping each server process at 8 keeps overlapping Cloud Run revisions during
// a rolling deploy within budget while database/sql queues bursts (#382).
const defaultPostgresMaxOpenConns = 8

func postgresMaxOpenConns() int {
	if v := strings.TrimSpace(os.Getenv("UNISON_DB_MAX_CONNS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultPostgresMaxOpenConns
}

func configurePostgresPool(conn *sql.DB) {
	maxOpen := postgresMaxOpenConns()
	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(min(maxOpen, 4))
	conn.SetConnMaxIdleTime(2 * time.Minute)
	conn.SetConnMaxLifetime(30 * time.Minute)
}

// openDB opens the database for dsn and applies the schema.
func openDB(dsn string) (db, error) {
	if IsPostgresDSN(dsn) {
		conn, err := sql.Open("pgx", dsn)
		if err != nil {
			return db{}, err
		}
		configurePostgresPool(conn)
		d := db{DB: conn, pg: true}
		// Lock while creating the schema so overlapping instances during a
		// rollout don't race on CREATE ... IF NOT EXISTS.
		if err := d.applySchema("SELECT pg_advisory_xact_lock(?)", postgresSchema); err != nil {
			conn.Close()
			return db{}, err
		}
		return d, nil
	}
	conn, err := sql.Open("sqlite", dsn+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return db{}, err
	}
	// A single connection serializes all access, which makes every
	// transaction (notably the backlog assign) trivially atomic.
	conn.SetMaxOpenConns(1)
	d := db{DB: conn}
	if err := d.applySchema("", sqliteSchema); err != nil {
		conn.Close()
		return db{}, err
	}
	return d, nil
}

func (d db) applySchema(lock, schema string) error {
	t, err := d.Begin()
	if err != nil {
		return err
	}
	defer t.Rollback()
	if lock != "" {
		if _, err := t.Exec(rebind(d.pg, lock), writeLockKey); err != nil {
			return err
		}
	}
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := t.Exec(stmt); err != nil {
			return err
		}
	}
	// Data migrations: idempotent statements safe to run on every boot.
	//
	// The metrics feature was removed (backlog #22). Its table only referenced
	// other tables (workspace, item, creator) and nothing references it, so it
	// can be dropped outright (its unique index goes with it). "Track
	// metric: …" backlog items stay as ordinary items. This step can go once
	// every deployment has booted past it.
	if _, err := t.Exec(`DROP TABLE IF EXISTS metrics`); err != nil {
		return fmt.Errorf("dropping the removed metrics table: %w", err)
	}
	// The inbox was replaced by action-required chat messages (backlog #49);
	// nothing references its table, and open entries are dropped with it.
	if _, err := t.Exec(`DROP TABLE IF EXISTS inbox`); err != nil {
		return fmt.Errorf("dropping the removed inbox table: %w", err)
	}
	if _, err := t.Exec(migrateRepoURLs); err != nil {
		return fmt.Errorf("migrating repo_url into workspace_repos: %w", err)
	}
	if err := d.addParticipantColumns(t); err != nil {
		return err
	}
	if err := d.mergeAccountParticipants(t); err != nil {
		return fmt.Errorf("merging each account's participants: %w", err)
	}
	// Workspaces got an owner (#296): each unowned workspace goes to its
	// earliest member. Idempotent: owned workspaces are left alone.
	if _, err := t.Exec(assignOwners); err != nil {
		return fmt.Errorf("assigning workspace owners: %w", err)
	}
	// Assignment was decoupled from progress (#146): items being worked on
	// now have status "in_progress" instead of "assigned".
	if _, err := t.Exec(`UPDATE items SET status = 'in_progress' WHERE status = 'assigned'`); err != nil {
		return fmt.Errorf("migrating assigned items to in_progress: %w", err)
	}
	return t.Commit()
}

// assignOwners makes each workspace without an owner owned by its earliest
// member (if it has any).
const assignOwners = `UPDATE workspaces SET owner_user_id = (SELECT m.user_id FROM memberships m
	WHERE m.workspace_id = workspaces.id ORDER BY m.created_at, m.id LIMIT 1)
	WHERE owner_user_id IS NULL`

// participantRefs are the columns that point at a participant, other than
// reactions and message_actions (unique per participant; merged separately).
var participantRefs = []struct{ table, column string }{
	{"messages", "author_id"},
	{"items", "assignee_id"},
	{"items", "created_by"},
	{"item_comments", "author_id"},
	{"item_prs", "added_by"},
	{"webhooks", "created_by"},
	{"schedules", "created_by"},
	{"agent_passes", "participant_id"},
	{"events", "actor_id"},
	{"images", "uploaded_by"},
	{"artifacts", "uploaded_by"},
	{"artifacts", "updated_by"},
	{"workspace_links", "added_by"},
	{"todos", "creator_id"},
	{"todos", "assignee_id"},
	{"todos", "done_by_id"},
	{"sections", "created_by"},
	{"items", "answered_by_id"},
	{"ideas", "created_by"},
	{"ideas", "promoted_by"},
	{"idea_comments", "author_id"},
	{"feedback_reports", "created_by"},
	{"feedback_reports", "promoted_by"},
}

// mergeAccountParticipants gives every account a single participant per
// workspace (#99). Before sign-in was the way to join on each device, an
// account could end up with several (one per device), and the server acted
// as whichever was seen last. For each (workspace, account) with more than
// one, the oldest stays: everything the others did moves to it (a reaction
// or an action both had is kept once; an action either marked done stays
// done), it keeps the latest last-seen time, and the others are deleted
// (their participant tokens stop working). A unique index then keeps it to
// one. Idempotent: once merged there is nothing to do.
func (d db) mergeAccountParticipants(t *sql.Tx) error {
	rows, err := t.Query(`SELECT p.id, k.keep FROM participants p
		JOIN (SELECT workspace_id, user_id, MIN(id) AS keep FROM participants
			WHERE user_id IS NOT NULL GROUP BY workspace_id, user_id HAVING COUNT(*) > 1) k
		ON k.workspace_id = p.workspace_id AND k.user_id = p.user_id
		WHERE p.id <> k.keep ORDER BY p.id`)
	if err != nil {
		return err
	}
	type merge struct{ dup, keep int64 }
	var merges []merge
	for rows.Next() {
		var m merge
		if err := rows.Scan(&m.dup, &m.keep); err != nil {
			rows.Close()
			return err
		}
		merges = append(merges, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range merges {
		if err := d.mergeParticipant(t, m.dup, m.keep); err != nil {
			return fmt.Errorf("participant %d into %d: %w", m.dup, m.keep, err)
		}
	}
	_, err = t.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS participants_user_once ON participants(workspace_id, user_id) WHERE user_id IS NOT NULL`)
	return err
}

// mergeParticipant moves everything participant dup did to keep and
// deletes dup (see mergeAccountParticipants).
func (d db) mergeParticipant(t *sql.Tx, dup, keep int64) error {
	var stmts []struct {
		q    string
		args []any
	}
	add := func(q string, args ...any) {
		stmts = append(stmts, struct {
			q    string
			args []any
		}{q, args})
	}
	for _, r := range participantRefs {
		add(`UPDATE `+r.table+` SET `+r.column+` = ? WHERE `+r.column+` = ?`, keep, dup)
	}
	add(`DELETE FROM reactions WHERE participant_id = ? AND EXISTS (SELECT 1 FROM reactions r
		WHERE r.message_id = reactions.message_id AND r.emoji = reactions.emoji AND r.participant_id = ?)`, dup, keep)
	add(`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`, keep, dup)
	add(`UPDATE message_actions SET done_at = (SELECT a.done_at FROM message_actions a
		WHERE a.message_id = message_actions.message_id AND a.participant_id = ?)
		WHERE participant_id = ? AND done_at IS NULL`, dup, keep)
	add(`DELETE FROM message_actions WHERE participant_id = ? AND message_id IN
		(SELECT message_id FROM message_actions WHERE participant_id = ?)`, dup, keep)
	add(`UPDATE message_actions SET participant_id = ? WHERE participant_id = ?`, keep, dup)
	add(`UPDATE participants SET last_seen_at = (SELECT MAX(last_seen_at) FROM participants WHERE id IN (?, ?)) WHERE id = ?`, keep, dup, keep)
	add(`DELETE FROM participants WHERE id = ?`, dup)
	for _, s := range stmts {
		if _, err := t.Exec(rebind(d.pg, s.q), s.args...); err != nil {
			return fmt.Errorf("%.60s…: %w", strings.Join(strings.Fields(s.q), " "), err)
		}
	}
	return nil
}

// addedColumns are columns added to tables after they were first deployed,
// each nullable so existing rows (NULL) keep working unchanged:
//   - user_id: the account a participant is linked to (membership, #15);
//   - sponsor_user_id: the member who invited an agent with a pass (#16);
//   - token_expires_at: when a pass-joined agent's token lapses (sliding,
//     90 days after last use); NULL for everyone else (no expiry);
//   - revoked_at: when the sponsor revoked an agent's credential (#18).
//
// oauth_states.link_user_id (#18) marks a pending OAuth login that links a
// new identity to an already signed-in user; NULL for ordinary sign-ins.
// oauth_states.app_challenge (#45) is a native app's PKCE challenge for its
// one-time sign-in code; NULL for browser sign-ins.
// messages.item_id (#27) ties a chat message to the backlog item it is
// about; NULL for most messages. participants.last_active_at (#37) is an
// agent's last activity (NULL for humans, and for agents until next seen);
// participants.revoke_reason is "idle" for agents logged out after
// AgentIdleTimeout without activity (NULL otherwise).
var addedColumns = []struct{ table, name, sqlite, pg string }{
	{"participants", "user_id", "INTEGER REFERENCES users(id)", "BIGINT REFERENCES users(id)"},
	{"participants", "sponsor_user_id", "INTEGER REFERENCES users(id)", "BIGINT REFERENCES users(id)"},
	{"participants", "token_expires_at", "INTEGER", "BIGINT"},
	{"participants", "revoked_at", "INTEGER", "BIGINT"},
	{"oauth_states", "link_user_id", "INTEGER", "BIGINT"},
	{"messages", "item_id", "INTEGER REFERENCES items(id)", "BIGINT REFERENCES items(id)"},
	{"participants", "last_active_at", "INTEGER", "BIGINT"},
	{"participants", "revoke_reason", "TEXT", "TEXT"},
	{"oauth_states", "app_challenge", "TEXT", "TEXT"},
	// items.schedule_id (#112) is the schedule that created an item (a
	// recurring run); NULL for others. No foreign key: removing a schedule
	// leaves its items alone.
	{"items", "schedule_id", "INTEGER", "BIGINT"},
	// participants.read_up_to (#124) is the newest chat message the
	// participant has read; NULL until they read any.
	{"participants", "read_up_to", "INTEGER", "BIGINT"},
	// participants.model (#304) is the AI model an agent says it runs on;
	// NULL when it hasn't said.
	{"participants", "model", "TEXT", "TEXT"},
	// workspaces.github_token (#127) is a token for reading the workspace
	// repositories' pull requests (the Pending review list); NULL if none.
	// Write-only through the API.
	{"workspaces", "github_token", "TEXT", "TEXT"},
	// devices.apns_env (#137) is the APNs environment a device token is
	// for: "sandbox" or "production"; NULL for devices registered before,
	// which get the server's default (APNS_SANDBOX).
	{"devices", "apns_env", "TEXT", "TEXT"},
	// workspaces.owner_user_id (#296) is the account that owns the
	// workspace (see assignOwners); NULL until it has a member.
	{"workspaces", "owner_user_id", "INTEGER REFERENCES users(id)", "BIGINT REFERENCES users(id)"},
	// workspaces.product_url (#298) is where the product the workspace
	// builds is deployed; NULL if none.
	{"workspaces", "product_url", "TEXT", "TEXT"},
	// Custom sections and structured decision choices on items (#919).
	{"items", "section_id", "INTEGER REFERENCES sections(id) ON DELETE SET NULL", "BIGINT REFERENCES sections(id) ON DELETE SET NULL"},
	{"items", "choices_json", "TEXT NOT NULL DEFAULT '[]'", "TEXT NOT NULL DEFAULT '[]'"},
	{"items", "close_on_answer", "INTEGER NOT NULL DEFAULT 0", "BOOLEAN NOT NULL DEFAULT FALSE"},
	{"items", "answered_choice", "TEXT NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"},
	{"items", "answered_by_id", "INTEGER REFERENCES participants(id) ON DELETE SET NULL", "BIGINT REFERENCES participants(id) ON DELETE SET NULL"},
	{"items", "answered_at", "INTEGER", "BIGINT"},
	// Per-workspace sequential item numbering (#920).
	{"workspaces", "next_item_num", "INTEGER NOT NULL DEFAULT 1", "BIGINT NOT NULL DEFAULT 1"},
	{"items", "number", "INTEGER", "BIGINT"},
	// Optional built-in Send feedback dialog & triage view (#281).
	{"workspaces", "feedback_enabled", "INTEGER NOT NULL DEFAULT 0", "BOOLEAN NOT NULL DEFAULT FALSE"},
	// workspaces.instructions / instructions_path / instructions_updated_at:
	// opt-in per-workspace agent instructions.
	{"workspaces", "instructions", "TEXT NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"},
	{"workspaces", "instructions_path", "TEXT NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"},
	{"workspaces", "instructions_updated_at", "INTEGER NOT NULL DEFAULT 0", "BIGINT NOT NULL DEFAULT 0"},
}

// addParticipantColumns adds addedColumns to databases created before them,
// plus their indexes. Idempotent: it runs on every boot.
func (d db) addParticipantColumns(t *sql.Tx) error {
	for _, c := range addedColumns {
		if err := d.addColumn(t, c.table, c.name, map[bool]string{false: c.sqlite, true: c.pg}[d.pg]); err != nil {
			return fmt.Errorf("adding %s.%s: %w", c.table, c.name, err)
		}
	}
	if err := d.backfillItemNumbers(t); err != nil {
		return fmt.Errorf("backfilling item numbers: %w", err)
	}
	for _, q := range []string{
		`CREATE INDEX IF NOT EXISTS participants_user ON participants(user_id)`,
		`CREATE INDEX IF NOT EXISTS participants_sponsor ON participants(sponsor_user_id)`,
		`CREATE INDEX IF NOT EXISTS messages_item ON messages(item_id)`,
		`CREATE INDEX IF NOT EXISTS items_schedule ON items(schedule_id)`,
		`CREATE INDEX IF NOT EXISTS items_section ON items(workspace_id, section_id, status, position)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS items_ws_number ON items(workspace_id, number)`,
	} {
		if _, err := t.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// backfillItemNumbers assigns sequential per-workspace numbers (1, 2, ...) in
// id order to any items missing a positive number, and ensures every
// workspace's monotonic next_item_num counter is at least MAX(number) + 1 (#920).
func (d db) backfillItemNumbers(t *sql.Tx) error {
	rows, err := t.Query(`SELECT id, workspace_id FROM items WHERE number IS NULL OR number <= 0 ORDER BY workspace_id, id ASC`)
	if err != nil {
		return err
	}
	type unnumbered struct {
		id   int64
		wsID string
	}
	var pending []unnumbered
	for rows.Next() {
		var u unnumbered
		if err := rows.Scan(&u.id, &u.wsID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var curWS string
	var curNum int64
	for _, u := range pending {
		if u.wsID != curWS {
			curWS = u.wsID
			var maxNum, nextNum int64
			q := `SELECT COALESCE((SELECT MAX(number) FROM items WHERE workspace_id = ? AND number > 0), 0),
				COALESCE((SELECT next_item_num FROM workspaces WHERE id = ?), 1)`
			if err := t.QueryRow(rebind(d.pg, q), curWS, curWS).Scan(&maxNum, &nextNum); err != nil {
				return err
			}
			if maxNum == 0 {
				curNum = 0
			} else {
				curNum = max(maxNum, nextNum-1)
			}
		}
		curNum++
		if _, err := t.Exec(rebind(d.pg, `UPDATE items SET number = ? WHERE id = ?`), curNum, u.id); err != nil {
			return err
		}
	}

	_, err = t.Exec(`UPDATE workspaces SET next_item_num = (
		SELECT COALESCE(MAX(i.number), 0) + 1 FROM items i WHERE i.workspace_id = workspaces.id
	)
	WHERE next_item_num < (
		SELECT COALESCE(MAX(i.number), 0) + 1 FROM items i WHERE i.workspace_id = workspaces.id
	) OR next_item_num < 1`)
	return err
}

// addColumn adds a column unless it exists. It checks first: on Postgres
// even a no-op ALTER TABLE takes an exclusive lock on the table.
func (d db) addColumn(t *sql.Tx, table, column, def string) error {
	exists := `SELECT COUNT(*) FROM pragma_table_info('` + table + `') WHERE name = ?`
	add := `ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + def
	if d.pg {
		exists = `SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = '` + table + `' AND column_name = $1`
		add = `ALTER TABLE ` + table + ` ADD COLUMN IF NOT EXISTS ` + column + ` ` + def
	}
	var n int
	if err := t.QueryRow(exists, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := t.Exec(add)
	return err
}

// begin starts a write transaction, taking the writer lock on Postgres.
func (d db) begin(ctx context.Context) (*tx, error) {
	t, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	w := &tx{Tx: t, pg: d.pg}
	if d.pg {
		if _, err := w.Exec("SELECT pg_advisory_xact_lock(?)", writeLockKey); err != nil {
			t.Rollback()
			return nil, err
		}
	}
	return w, nil
}

// beginRead starts a read-only transaction: a consistent snapshot that,
// unlike begin, doesn't take the write lock on Postgres.
func (d db) beginRead(ctx context.Context) (*tx, error) {
	var opts *sql.TxOptions
	if d.pg {
		opts = &sql.TxOptions{ReadOnly: true}
	}
	t, err := d.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &tx{Tx: t, pg: d.pg}, nil
}

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS workspaces (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	repo_url TEXT NOT NULL DEFAULT '',
	canvas_url TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	next_item_num INTEGER NOT NULL DEFAULT 1,
	feedback_enabled INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS participants (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	emoji TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT '',
	token TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS participants_name
	ON participants(workspace_id, name COLLATE NOCASE);
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id INTEGER NOT NULL REFERENCES participants(id),
	parent_id INTEGER REFERENCES messages(id),
	body TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_ws ON messages(workspace_id, id);
CREATE TABLE IF NOT EXISTS sections (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	slug TEXT NOT NULL,
	name TEXT NOT NULL,
	icon TEXT NOT NULL DEFAULT 'folder',
	notify INTEGER NOT NULL DEFAULT 0,
	position INTEGER NOT NULL,
	created_by INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (workspace_id, slug)
);
CREATE INDEX IF NOT EXISTS sections_ws ON sections(workspace_id, position, id);
CREATE TABLE IF NOT EXISTS items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	number INTEGER,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	position INTEGER NOT NULL,
	assignee_id INTEGER REFERENCES participants(id),
	lease_expires_at INTEGER,
	created_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	closed_at INTEGER,
	close_note TEXT NOT NULL DEFAULT '',
	section_id INTEGER REFERENCES sections(id) ON DELETE SET NULL,
	choices_json TEXT NOT NULL DEFAULT '[]',
	close_on_answer INTEGER NOT NULL DEFAULT 0,
	answered_choice TEXT NOT NULL DEFAULT '',
	answered_by_id INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	answered_at INTEGER
);
CREATE INDEX IF NOT EXISTS items_ws ON items(workspace_id, status, position);
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL,
	type TEXT NOT NULL,
	actor_id INTEGER,
	data TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS events_ws ON events(workspace_id, seq);
CREATE TABLE IF NOT EXISTS item_comments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id INTEGER NOT NULL REFERENCES items(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id INTEGER NOT NULL REFERENCES participants(id),
	body TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS item_comments_item ON item_comments(item_id, id);
CREATE INDEX IF NOT EXISTS item_comments_ws ON item_comments(workspace_id);
CREATE TABLE IF NOT EXISTS item_prs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	item_id INTEGER NOT NULL REFERENCES items(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	url TEXT NOT NULL,
	added_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL,
	UNIQUE (item_id, url)
);
CREATE INDEX IF NOT EXISTS item_prs_ws ON item_prs(workspace_id);
CREATE TABLE IF NOT EXISTS item_needs (
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	item_id INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	needs_item_id INTEGER NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (item_id, needs_item_id)
);
CREATE INDEX IF NOT EXISTS item_needs_ws_item ON item_needs(workspace_id, item_id);
CREATE INDEX IF NOT EXISTS item_needs_ws_needs ON item_needs(workspace_id, needs_item_id);
CREATE TABLE IF NOT EXISTS workspace_links (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	position INTEGER NOT NULL,
	added_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS workspace_links_ws ON workspace_links(workspace_id);
CREATE TABLE IF NOT EXISTS workspace_repos (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	url TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	position INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (workspace_id, url)
);
CREATE TABLE IF NOT EXISTS schedules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	cadence TEXT NOT NULL,
	weekday TEXT NOT NULL DEFAULT '',
	created_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL,
	next_due_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS schedules_ws ON schedules(workspace_id, next_due_at);
CREATE TABLE IF NOT EXISTS webhooks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	instructions TEXT NOT NULL DEFAULT '',
	token TEXT NOT NULL UNIQUE,
	signing_secret TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS webhook_deliveries (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	webhook_id INTEGER NOT NULL REFERENCES webhooks(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	received_at INTEGER NOT NULL,
	source TEXT NOT NULL,
	event TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL,
	headers TEXT NOT NULL,
	payload TEXT NOT NULL,
	size INTEGER NOT NULL,
	truncated INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS webhook_deliveries_hook ON webhook_deliveries(webhook_id, id);
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	display_name TEXT NOT NULL DEFAULT '',
	avatar_url TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS user_identities (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL REFERENCES users(id),
	provider TEXT NOT NULL,
	subject TEXT NOT NULL,
	email TEXT NOT NULL DEFAULT '',
	email_verified INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	UNIQUE (provider, subject)
);
CREATE INDEX IF NOT EXISTS user_identities_user ON user_identities(user_id);
CREATE TABLE IF NOT EXISTS sessions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL REFERENCES users(id),
	token_hash TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	revoked_at INTEGER
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS oauth_states (
	state_hash TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	verifier TEXT NOT NULL,
	return_to TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS device_codes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	device_code_hash TEXT NOT NULL UNIQUE,
	user_code TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL,
	user_id INTEGER REFERENCES users(id),
	interval_secs INTEGER NOT NULL,
	last_poll_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS memberships (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	user_id INTEGER NOT NULL REFERENCES users(id),
	created_at INTEGER NOT NULL,
	UNIQUE (workspace_id, user_id)
);
CREATE TABLE IF NOT EXISTS agent_passes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	pass_hash TEXT NOT NULL UNIQUE,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	sponsor_user_id INTEGER NOT NULL REFERENCES users(id),
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at INTEGER,
	participant_id INTEGER REFERENCES participants(id)
);
CREATE TABLE IF NOT EXISTS workspace_invites (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	email TEXT,
	token_hash TEXT UNIQUE,
	created_by INTEGER NOT NULL REFERENCES users(id),
	created_at INTEGER NOT NULL,
	expires_at INTEGER,
	uses INTEGER NOT NULL DEFAULT 0,
	used_at INTEGER,
	revoked_at INTEGER
);
CREATE INDEX IF NOT EXISTS workspace_invites_ws ON workspace_invites(workspace_id);
CREATE TABLE IF NOT EXISTS reactions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	message_id INTEGER NOT NULL REFERENCES messages(id),
	participant_id INTEGER NOT NULL REFERENCES participants(id),
	emoji TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE (message_id, participant_id, emoji)
);
CREATE INDEX IF NOT EXISTS reactions_ws ON reactions(workspace_id, message_id);
CREATE TABLE IF NOT EXISTS message_actions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	message_id INTEGER NOT NULL REFERENCES messages(id),
	participant_id INTEGER NOT NULL REFERENCES participants(id),
	done_at INTEGER,
	UNIQUE (message_id, participant_id)
);
CREATE INDEX IF NOT EXISTS message_actions_participant ON message_actions(participant_id, done_at);
CREATE INDEX IF NOT EXISTS message_actions_ws ON message_actions(workspace_id, message_id);
CREATE TABLE IF NOT EXISTS devices (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL REFERENCES users(id),
	apns_token TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	session_id INTEGER REFERENCES sessions(id),
	created_at INTEGER NOT NULL,
	last_used_at INTEGER
);
CREATE INDEX IF NOT EXISTS devices_user ON devices(user_id);
CREATE INDEX IF NOT EXISTS devices_session ON devices(session_id);
CREATE TABLE IF NOT EXISTS app_codes (
	code_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id),
	challenge TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS images (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	content_type TEXT NOT NULL,
	size INTEGER NOT NULL,
	data BLOB NOT NULL,
	uploaded_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS images_ws ON images(workspace_id);
CREATE TABLE IF NOT EXISTS todos (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	creator_id INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	assignee_id INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
	item_id INTEGER REFERENCES items(id) ON DELETE SET NULL,
	pr_url TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	snoozed_until INTEGER,
	done_note TEXT NOT NULL DEFAULT '',
	done_by_id INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	done_at INTEGER
);
CREATE INDEX IF NOT EXISTS todos_ws ON todos(workspace_id, status, id);
CREATE INDEX IF NOT EXISTS todos_assignee ON todos(assignee_id, status);
CREATE INDEX IF NOT EXISTS todos_pr ON todos(workspace_id, status, pr_url);
CREATE TABLE IF NOT EXISTS artifacts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	mime_type TEXT NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	data BLOB NOT NULL,
	item_id INTEGER REFERENCES items(id) ON DELETE SET NULL,
	uploaded_by INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	updated_by INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	version INTEGER NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX IF NOT EXISTS artifacts_ws_name ON artifacts(workspace_id, lower(name));
CREATE INDEX IF NOT EXISTS artifacts_ws_updated ON artifacts(workspace_id, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS artifacts_item ON artifacts(workspace_id, item_id);
CREATE TABLE IF NOT EXISTS ideas (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	created_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	promoted_item_id INTEGER,
	promoted_by INTEGER REFERENCES participants(id),
	promoted_at INTEGER
);
CREATE INDEX IF NOT EXISTS ideas_ws ON ideas(workspace_id, status);
CREATE TABLE IF NOT EXISTS idea_comments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	idea_id INTEGER NOT NULL REFERENCES ideas(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id INTEGER NOT NULL REFERENCES participants(id),
	body TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idea_comments_idea ON idea_comments(idea_id, id);
CREATE INDEX IF NOT EXISTS idea_comments_ws ON idea_comments(workspace_id);
CREATE TABLE IF NOT EXISTS feedback_reports (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind TEXT NOT NULL,
	severity TEXT NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	image_url TEXT NOT NULL DEFAULT '',
	page_url TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	created_by INTEGER NOT NULL REFERENCES participants(id),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	promoted_item_id INTEGER REFERENCES items(id) ON DELETE SET NULL,
	promoted_by INTEGER REFERENCES participants(id) ON DELETE SET NULL,
	promoted_at INTEGER
);
CREATE INDEX IF NOT EXISTS feedback_reports_ws ON feedback_reports(workspace_id, status, id DESC);
CREATE TABLE IF NOT EXISTS mcp_oauth_clients (
	client_id TEXT PRIMARY KEY,
	client_name TEXT NOT NULL DEFAULT '',
	redirect_uris TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_oauth_codes (
	code_hash TEXT PRIMARY KEY,
	client_id TEXT NOT NULL,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	workspace_id TEXT NOT NULL DEFAULT '',
	agent_name TEXT NOT NULL DEFAULT '',
	agent_emoji TEXT NOT NULL DEFAULT '',
	redirect_uri TEXT NOT NULL,
	code_challenge TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at INTEGER
);
CREATE TABLE IF NOT EXISTS mcp_oauth_tokens (
	token_hash TEXT PRIMARY KEY,
	refresh_hash TEXT NOT NULL UNIQUE,
	client_id TEXT NOT NULL,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	workspace_id TEXT NOT NULL DEFAULT '',
	participant_id INTEGER REFERENCES participants(id) ON DELETE CASCADE,
	agent_token TEXT NOT NULL DEFAULT '',
	user_token TEXT NOT NULL DEFAULT '',
	expires_at INTEGER NOT NULL,
	revoked_at INTEGER,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS user_settings (
	user_id INTEGER NOT NULL REFERENCES users(id),
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, key)
);
`

// postgresSchema mirrors sqliteSchema. Timestamps are Unix milliseconds in
// BIGINT; names are unique case-insensitively via an index on lower(name).
const postgresSchema = `
CREATE TABLE IF NOT EXISTS workspaces (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	repo_url TEXT NOT NULL DEFAULT '',
	canvas_url TEXT NOT NULL DEFAULT '',
	created_at BIGINT NOT NULL,
	next_item_num BIGINT NOT NULL DEFAULT 1,
	feedback_enabled BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE TABLE IF NOT EXISTS participants (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	emoji TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT '',
	token TEXT NOT NULL UNIQUE,
	created_at BIGINT NOT NULL,
	last_seen_at BIGINT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS participants_name
	ON participants(workspace_id, lower(name));
CREATE TABLE IF NOT EXISTS messages (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id BIGINT NOT NULL REFERENCES participants(id),
	parent_id BIGINT REFERENCES messages(id),
	body TEXT NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_ws ON messages(workspace_id, id);
CREATE TABLE IF NOT EXISTS sections (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	slug TEXT NOT NULL,
	name TEXT NOT NULL,
	icon TEXT NOT NULL DEFAULT 'folder',
	notify BOOLEAN NOT NULL DEFAULT FALSE,
	position BIGINT NOT NULL,
	created_by BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	created_at BIGINT NOT NULL,
	UNIQUE (workspace_id, slug)
);
CREATE INDEX IF NOT EXISTS sections_ws ON sections(workspace_id, position, id);
CREATE TABLE IF NOT EXISTS items (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	number BIGINT,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	position BIGINT NOT NULL,
	assignee_id BIGINT REFERENCES participants(id),
	lease_expires_at BIGINT,
	created_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL,
	closed_at BIGINT,
	close_note TEXT NOT NULL DEFAULT '',
	section_id BIGINT REFERENCES sections(id) ON DELETE SET NULL,
	choices_json TEXT NOT NULL DEFAULT '[]',
	close_on_answer BOOLEAN NOT NULL DEFAULT FALSE,
	answered_choice TEXT NOT NULL DEFAULT '',
	answered_by_id BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	answered_at BIGINT
);
CREATE INDEX IF NOT EXISTS items_ws ON items(workspace_id, status, position);
CREATE TABLE IF NOT EXISTS events (
	seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL,
	type TEXT NOT NULL,
	actor_id BIGINT,
	data TEXT NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_ws ON events(workspace_id, seq);
CREATE TABLE IF NOT EXISTS item_comments (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	item_id BIGINT NOT NULL REFERENCES items(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id BIGINT NOT NULL REFERENCES participants(id),
	body TEXT NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS item_comments_item ON item_comments(item_id, id);
CREATE INDEX IF NOT EXISTS item_comments_ws ON item_comments(workspace_id);
CREATE TABLE IF NOT EXISTS item_prs (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	item_id BIGINT NOT NULL REFERENCES items(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	url TEXT NOT NULL,
	added_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL,
	UNIQUE (item_id, url)
);
CREATE INDEX IF NOT EXISTS item_prs_ws ON item_prs(workspace_id);
CREATE TABLE IF NOT EXISTS item_needs (
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	item_id BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	needs_item_id BIGINT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
	created_at BIGINT NOT NULL,
	PRIMARY KEY (item_id, needs_item_id)
);
CREATE INDEX IF NOT EXISTS item_needs_ws_item ON item_needs(workspace_id, item_id);
CREATE INDEX IF NOT EXISTS item_needs_ws_needs ON item_needs(workspace_id, needs_item_id);
CREATE TABLE IF NOT EXISTS workspace_links (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	url TEXT NOT NULL,
	position BIGINT NOT NULL,
	added_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS workspace_links_ws ON workspace_links(workspace_id);
CREATE TABLE IF NOT EXISTS workspace_repos (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	url TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	position BIGINT NOT NULL,
	created_at BIGINT NOT NULL,
	UNIQUE (workspace_id, url)
);
CREATE TABLE IF NOT EXISTS schedules (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	cadence TEXT NOT NULL,
	weekday TEXT NOT NULL DEFAULT '',
	created_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL,
	next_due_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS schedules_ws ON schedules(workspace_id, next_due_at);
CREATE TABLE IF NOT EXISTS webhooks (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	instructions TEXT NOT NULL DEFAULT '',
	token TEXT NOT NULL UNIQUE,
	signing_secret TEXT NOT NULL DEFAULT '',
	enabled BOOLEAN NOT NULL DEFAULT TRUE,
	created_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS webhook_deliveries (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	webhook_id BIGINT NOT NULL REFERENCES webhooks(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	received_at BIGINT NOT NULL,
	source TEXT NOT NULL,
	event TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL,
	headers TEXT NOT NULL,
	payload TEXT NOT NULL,
	size BIGINT NOT NULL,
	truncated BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS webhook_deliveries_hook ON webhook_deliveries(webhook_id, id);
CREATE TABLE IF NOT EXISTS users (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	display_name TEXT NOT NULL DEFAULT '',
	avatar_url TEXT NOT NULL DEFAULT '',
	created_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS user_identities (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id),
	provider TEXT NOT NULL,
	subject TEXT NOT NULL,
	email TEXT NOT NULL DEFAULT '',
	email_verified BOOLEAN NOT NULL DEFAULT FALSE,
	created_at BIGINT NOT NULL,
	UNIQUE (provider, subject)
);
CREATE INDEX IF NOT EXISTS user_identities_user ON user_identities(user_id);
CREATE TABLE IF NOT EXISTS sessions (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id),
	token_hash TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	created_at BIGINT NOT NULL,
	last_seen_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL,
	revoked_at BIGINT
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS oauth_states (
	state_hash TEXT PRIMARY KEY,
	provider TEXT NOT NULL,
	verifier TEXT NOT NULL,
	return_to TEXT NOT NULL,
	expires_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS device_codes (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	device_code_hash TEXT NOT NULL UNIQUE,
	user_code TEXT NOT NULL UNIQUE,
	status TEXT NOT NULL,
	user_id BIGINT REFERENCES users(id),
	interval_secs BIGINT NOT NULL,
	last_poll_at BIGINT NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS memberships (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	user_id BIGINT NOT NULL REFERENCES users(id),
	created_at BIGINT NOT NULL,
	UNIQUE (workspace_id, user_id)
);
CREATE TABLE IF NOT EXISTS agent_passes (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	pass_hash TEXT NOT NULL UNIQUE,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	sponsor_user_id BIGINT NOT NULL REFERENCES users(id),
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL,
	used_at BIGINT,
	participant_id BIGINT REFERENCES participants(id)
);
CREATE TABLE IF NOT EXISTS workspace_invites (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	email TEXT,
	token_hash TEXT UNIQUE,
	created_by BIGINT NOT NULL REFERENCES users(id),
	created_at BIGINT NOT NULL,
	expires_at BIGINT,
	uses BIGINT NOT NULL DEFAULT 0,
	used_at BIGINT,
	revoked_at BIGINT
);
CREATE INDEX IF NOT EXISTS workspace_invites_ws ON workspace_invites(workspace_id);
CREATE TABLE IF NOT EXISTS reactions (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	message_id BIGINT NOT NULL REFERENCES messages(id),
	participant_id BIGINT NOT NULL REFERENCES participants(id),
	emoji TEXT NOT NULL,
	created_at BIGINT NOT NULL,
	UNIQUE (message_id, participant_id, emoji)
);
CREATE INDEX IF NOT EXISTS reactions_ws ON reactions(workspace_id, message_id);
CREATE TABLE IF NOT EXISTS message_actions (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	message_id BIGINT NOT NULL REFERENCES messages(id),
	participant_id BIGINT NOT NULL REFERENCES participants(id),
	done_at BIGINT,
	UNIQUE (message_id, participant_id)
);
CREATE INDEX IF NOT EXISTS message_actions_participant ON message_actions(participant_id, done_at);
CREATE INDEX IF NOT EXISTS message_actions_ws ON message_actions(workspace_id, message_id);
CREATE TABLE IF NOT EXISTS devices (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id),
	apns_token TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	session_id BIGINT REFERENCES sessions(id),
	created_at BIGINT NOT NULL,
	last_used_at BIGINT
);
CREATE INDEX IF NOT EXISTS devices_user ON devices(user_id);
CREATE INDEX IF NOT EXISTS devices_session ON devices(session_id);
CREATE TABLE IF NOT EXISTS app_codes (
	code_hash TEXT PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id),
	challenge TEXT NOT NULL,
	expires_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS images (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	name TEXT NOT NULL,
	content_type TEXT NOT NULL,
	size BIGINT NOT NULL,
	data BYTEA NOT NULL,
	uploaded_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS images_ws ON images(workspace_id);
CREATE TABLE IF NOT EXISTS todos (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	creator_id BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	assignee_id BIGINT NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
	item_id BIGINT REFERENCES items(id) ON DELETE SET NULL,
	pr_url TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	snoozed_until BIGINT,
	done_note TEXT NOT NULL DEFAULT '',
	done_by_id BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	created_at BIGINT NOT NULL,
	done_at BIGINT
);
CREATE INDEX IF NOT EXISTS todos_ws ON todos(workspace_id, status, id);
CREATE INDEX IF NOT EXISTS todos_assignee ON todos(assignee_id, status);
CREATE INDEX IF NOT EXISTS todos_pr ON todos(workspace_id, status, pr_url);
CREATE TABLE IF NOT EXISTS artifacts (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	mime_type TEXT NOT NULL,
	size BIGINT NOT NULL,
	sha256 TEXT NOT NULL,
	data BYTEA NOT NULL,
	item_id BIGINT REFERENCES items(id) ON DELETE SET NULL,
	uploaded_by BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	updated_by BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL,
	version BIGINT NOT NULL DEFAULT 1
);
CREATE UNIQUE INDEX IF NOT EXISTS artifacts_ws_name ON artifacts(workspace_id, lower(name));
CREATE INDEX IF NOT EXISTS artifacts_ws_updated ON artifacts(workspace_id, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS artifacts_item ON artifacts(workspace_id, item_id);
CREATE TABLE IF NOT EXISTS ideas (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	created_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL,
	promoted_item_id BIGINT,
	promoted_by BIGINT REFERENCES participants(id),
	promoted_at BIGINT
);
CREATE INDEX IF NOT EXISTS ideas_ws ON ideas(workspace_id, status);
CREATE TABLE IF NOT EXISTS idea_comments (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	idea_id BIGINT NOT NULL REFERENCES ideas(id),
	workspace_id TEXT NOT NULL REFERENCES workspaces(id),
	author_id BIGINT NOT NULL REFERENCES participants(id),
	body TEXT NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS idea_comments_idea ON idea_comments(idea_id, id);
CREATE INDEX IF NOT EXISTS idea_comments_ws ON idea_comments(workspace_id);
CREATE TABLE IF NOT EXISTS feedback_reports (
	id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
	workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
	kind TEXT NOT NULL,
	severity TEXT NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	image_url TEXT NOT NULL DEFAULT '',
	page_url TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	created_by BIGINT NOT NULL REFERENCES participants(id),
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL,
	promoted_item_id BIGINT REFERENCES items(id) ON DELETE SET NULL,
	promoted_by BIGINT REFERENCES participants(id) ON DELETE SET NULL,
	promoted_at BIGINT
);
CREATE INDEX IF NOT EXISTS feedback_reports_ws ON feedback_reports(workspace_id, status, id DESC);
CREATE TABLE IF NOT EXISTS mcp_oauth_clients (
	client_id TEXT PRIMARY KEY,
	client_name TEXT NOT NULL DEFAULT '',
	redirect_uris TEXT NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS mcp_oauth_codes (
	code_hash TEXT PRIMARY KEY,
	client_id TEXT NOT NULL,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	workspace_id TEXT NOT NULL DEFAULT '',
	agent_name TEXT NOT NULL DEFAULT '',
	agent_emoji TEXT NOT NULL DEFAULT '',
	redirect_uri TEXT NOT NULL,
	code_challenge TEXT NOT NULL,
	expires_at BIGINT NOT NULL,
	used_at BIGINT
);
CREATE TABLE IF NOT EXISTS mcp_oauth_tokens (
	token_hash TEXT PRIMARY KEY,
	refresh_hash TEXT NOT NULL UNIQUE,
	client_id TEXT NOT NULL,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	workspace_id TEXT NOT NULL DEFAULT '',
	participant_id BIGINT REFERENCES participants(id) ON DELETE CASCADE,
	agent_token TEXT NOT NULL DEFAULT '',
	user_token TEXT NOT NULL DEFAULT '',
	expires_at BIGINT NOT NULL,
	revoked_at BIGINT,
	created_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS user_settings (
	user_id BIGINT NOT NULL REFERENCES users(id),
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY (user_id, key)
);
`
