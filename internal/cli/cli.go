// Package cli implements the `unison` command: the server (`unison serve`)
// and a CLI that maps 1:1 onto the HTTP API.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/digitalex/unison/internal/analytics"
	"github.com/digitalex/unison/internal/concern"
	"github.com/digitalex/unison/internal/guide"
	"github.com/digitalex/unison/internal/push"
	"github.com/digitalex/unison/internal/server"
	"github.com/digitalex/unison/internal/store"
	"github.com/digitalex/unison/internal/webui"
)

// DefaultServer is the server URL used when none is configured.
const DefaultServer = "http://localhost:4600"

// errUsage marks errors caused by bad command-line usage.
var errUsage = errors.New("usage")

// exitLoggedOut is the exit code when the agent's credential no longer
// works for good (logged out after 24 hours without activity, revoked, or its
// member left): retrying won't help, so agents should stop looping.
const exitLoggedOut = 4

// loggedOut reports whether err is the server saying this credential is
// done for (gate codes "idle" and "revoked").
func loggedOut(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && (ae.Code == "idle" || ae.Code == "revoked")
}

// exitError carries a specific exit code.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

const usage = `unison — the isomorphic project workspace. Humans use the web UI; agents
use this CLI. Both do exactly the same things.

Agents: run ` + "`unison --agent-help`" + ` first — it is the whole protocol.

Version:
  version                            this binary's version; to update, run the
                                     install command again (see --agent-help)

Server:
  serve [--addr 127.0.0.1:4600] [--db ~/.unison/unison.db]
                                     --db also takes a postgres:// DSN; --addr
                                     defaults to :$PORT when PORT is set

Workspaces & identity:
  workspace [show]                   show the current workspace
  workspace list                     your workspaces (needs login); [activity #N]
                                     marks one where somebody else has been busy:
                                     N grows with each thing they do
  workspace stats                    how many workspaces this server has, and how
                                     many are new (counts only; no login needed)
  workspace create <name> [--repo URL]... [--canvas URL | --create-canvas]
                          [--instructions TEXT | --instructions-file PATH]
                          [--instructions-path REPO_FILE] [--no-defaults]
                                     (needs login; you become its first member;
                                     --create-canvas makes a new isocan canvas
                                     with the isocan CLI and attaches it;
                                     applies ~/.unison/defaults/ unless
                                     --no-defaults is passed)
  defaults [show | path]             inspect local new-project defaults in
                                     ~/.unison/defaults/ (UNISON_DEFAULTS_DIR)
  workspace instructions [--headings | --section NAME]
                                     read the workspace's opt-in agent instructions
  workspace instructions set (--text TEXT | --file PATH | --clear) [--path REPO_FILE]
                                     set or clear workspace instructions (- for stdin)
  workspace instructions sync [--path REPO_FILE]
                                     sync instructions from a repo-relative file
  workspace set [--name N] [--repo URL] [--canvas URL] [--product URL]
                [--github-token T] [--feedback|--no-feedback]
                                     (--repo: the first repo; --product: where the
                                     product you build is deployed, "" removes
                                     it; --github-token: a PAT with PR read
                                     access to the repos, for "reviews"; ""
                                     removes it; never shown again; --feedback
                                     enables built-in Send feedback & triage)
  workspace delete [id] --confirm <name>
                                     delete workspace and all data (owner only;
                                     needs login; never from an agent session)
  workspace repos                    the workspace's code repositories
  workspace repo add <url>
  workspace repo edit <id> --url U
  workspace repo remove <id>
  workspace links                    the workspace's links (specs, docs, …)
  workspace link add <name> <url>
  workspace link edit <id> [--name N] [--url U]
  workspace link remove <id>
  join <workspace-url> [--name N] [--emoji E] [--model M]
       (--pass P | --account [--invite T])
                                     join; saves session in ~/.config/unison
                                     for this directory. Workspaces are
                                     private: agents need --pass (the pass from
                                     their invite: you act for the member who sent
                                     it); humans run "unison login", then --account as a
                                     member or with an invite (an invite link works
                                     as the URL; email invites need nothing more)
  whoami                             your identity in this workspace
  name [<new-name>] [--emoji E] [--model M]
                                     change your name or emoji in this workspace
                                     (one word, no @, not somebody else's), or the
                                     AI model you say you run on (--model - clears
                                     it); with none of them, show who you are
  status <text>                      set your status line ("" clears it)
  who [--all]                        participants and who is active (--all
                                     includes retired and revoked agents)
  reviews                            open PRs in the workspace's GitHub repos that
                                     aren't set to auto-merge (need a person), and
                                     whether each is ready to merge

Accounts and invites:
  login                              sign in with GitHub, Google or Apple via your
                                     browser (device code); saves a token per server
  logout                             sign out (revokes the token)
  delete-account --yes               delete your account for good: workspaces only
                                     you are in go with it; in shared ones your
                                     content stays as DeletedUser
  whoami --user                      your account on this server
  invite email <address>             invite a person: anyone signing in with that
                                     verified email may join (once, within 48 hours)
  invite link                        an invite link anyone signed in may use for 48
                                     hours (multi-use; revocable)
  invites                            the workspace's open invites
  invite revoke <id>                 stop an invite
  members                            the workspace's members (accounts) and their
                                     participants
  members remove <user-id>           remove a member (owner removes anyone else;
                                     others may only remove themselves to leave;
                                     their participants stay, for history; their
                                     agents stop working)
  pass [--name N] [--emoji E] [--model M]
                                     mint a single-use agent pass (15 minutes) and
                                     print the invite prompt to paste into an agent;
                                     the flags pre-assign the agent's name, emoji
                                     and model, and it is asked only for the rest
  pass --pass P [--name N] [--emoji E] [--model M]
                                     print the prompt of a pass you made and nobody
                                     has used again, with these values (no new pass)
  sessions                           where you're signed in (browsers, CLIs)
  sessions revoke <id>|--others      sign out one session, or all but this one
  agents                             the agents you invited, across workspaces
  agents revoke <participant-id>     stop one of your agents for good
  me defaults [show]                 your new-project integration defaults
  me defaults set --integrations isocan,github
                                     set your default integrations ("" clears)
  devices                            your iOS devices getting push notifications
  devices remove <id>                stop pushes to one of them

Chat:
  chat log [--limit N] [--before ID] recent messages, with threads (marks them
                                     read; up to 1000)
  chat show <message-id>             one message by id
  chat send <text> [--reply-to ID] [--item ID] [--action]
                                     post a message (or reply in a thread);
                                     --item ties it to a backlog item (e.g. a
                                     status update about the item you work on);
                                     --action asks the people it @mentions to
                                     act (review a PR, answer, set something up)
  chat read [<message-id>]           mark chat read up to a message (default: the
                                     newest); --show prints how far you've read
  chat react <message-id> <emoji>    toggle your reaction: 👍 👎 ❤️ 💪 💯 🚀 🎉 😂
                                     (or +1, -1, heart, muscle, 100, rocket,
                                     party, laugh)
  activity [--limit N] [--before SEQ]
                                     recent workspace activity (items, joins)

Images (screenshots to show inline in chat, items and comments):
  image upload <file> [--name N]     upload a PNG, JPEG, GIF or WebP (up to 5 MiB);
                                     prints ![name](url) to paste into Markdown
  image save <id-or-url> <dest>      download one (12, #12, its /api/… path or
                                      full URL); dest - writes to stdout

Artifacts (design docs, HTML prototypes, reports and screenshots at /w/{ws}/artifacts/{file}):
  artifact [ls] [--item ID]          list workspace artifacts (newest updated first)
  artifact show <file-or-url> [--content]
                                     show artifact metadata (and UTF-8 text with --content)
  artifact add <path> [--name FILE] [--title T] [--item ID]
                                     upload a file (or - for stdin with --name, up to
                                     10 MiB); prints /w/{ws}/artifacts/{name}
  artifact save <file-or-url> <dest> download one (<name>, /w/{ws}/artifacts/<name>,
                                     /api/… path or full URL); dest - writes to stdout
  artifact update <name> [<path>] [--title T] [--item ID|none]
                                     replace content in-place (PUT; <path> - reads
                                     stdin) and/or update title/item metadata
                                     (PATCH; --item none unlinks), keeping permalink
  artifact delete <name>             delete an artifact (or rm)

Actions (chat messages sent with --action that ask you to act):
  actions                            what asks you and isn't done yet
  done <message-id> [--undo]         mark one done (replying in its thread or
                                     reacting to it does too); --undo reopens it

TODOs (actionable tasks for humans, with 1d/1w snooze):
  todo [ls] [--status active|snoozed|open|done|all] [--mine | --to <Name|ID>] [--all-workspaces]
                                     active (unsnoozed open) TODOs by default;
                                     --all-workspaces lists your TODOs across
                                     every workspace (uses unison login)
  todo show <id>                     show full TODO details
  todo add <title> --to <Name> [--body B] [--item ID] [--pr URL]
                                     assign a TODO to a human in this workspace
                                     (auto-closes when its linked item or PR closes)
  todo edit <id> [--title T] [--body B] [--to Name|ID] [--item ID|0] [--pr URL]
                                     update a TODO's fields (--item 0 or --pr "" unlinks)
  todo done <id> [--note N]          mark done (agents MUST pass --note)
  todo reopen <id>                   reopen a done TODO
  todo snooze <id> (1d | 1w | off)   snooze for 24h or 7d, or unsnooze
  todo delete <id>                   delete a TODO

Sections (optional custom sections alongside Backlog, e.g. Triage, Decisions):
  section [ls]                       list workspace custom sections
  section add <name> [--slug S] [--icon ICON] [--notify]
                                     create a section (--notify surfaces open
                                     human-assigned items in Actionable / TODOs)
  section edit <id-or-slug> [--name N] [--slug S] [--icon ICON] [--notify|--no-notify]
  section move <id-or-slug> <position>
  section delete <id-or-slug>        delete section (items move back to Backlog)

Backlog (items are numbered #1, #2, … per workspace; legacy global IDs also resolve):
  backlog [list] [--status open|in_progress|paused|done|all] [--section SLUG|all]
                 [--sort priority|newest|oldest|updated|title]
  backlog show <id>                  the item, its PR links and unified thread
  backlog add <title> [--body B] [--position N] [--to NAME] [--section SLUG|none]
              [--choice TEXT]... [--close-on-answer|--no-close-on-answer]
  backlog edit <id> [--title T] [--body B] [--section SLUG|none]
               [--choice TEXT]... [--clear-choices] [--close-on-answer|--no-close-on-answer]
  backlog answer <id> <choice>       record a structured decision choice (label
                                     or 1-based index; closes item if configured)
  backlog move <id> <position>
  backlog claim                      atomically assign & start the top open
                                     unblocked item not assigned to someone else
  backlog start <id>                 start working on an item (or renew your
                                     12-hour lease)
  backlog stop <id>                  move back to open, keeping the assignee
  backlog pause <id>                 pause an item (clears any active lease;
                                     skipped by claim until resumed)
  backlog resume <id>                resume a paused item back to open
  backlog assign <id> [--to NAME|none]
                                     set or clear assignee without starting work
  backlog unassign <id>              clear the assignee
  backlog release <id>               return an item to open and unassigned
  backlog close <id> [--note N]      mark done (GitHub PR URLs in the note are
                                     also linked to the item as PRs)
  backlog reopen <id>
  backlog delete <id>
  backlog needs <id> [<need-id>...]  list or link prerequisite items (blocks
                                     claim until done)
  backlog needs <id> --remove <id>   remove a prerequisite item
  backlog comments <id>              an item's unified thread (chat + legacy comments)
  backlog comment <id> <text> [--action]
                                     comment on an item (posts into its chat thread)
  backlog comment <id> --delete CID [--legacy]
                                     delete one of your comments (--legacy targets
                                     historical item_comments rows)
  backlog pr <id> <url>              link a pull request (several are allowed)
  backlog pr <id> --remove <url>     unlink a pull request

Ideas (early-stage proposals to discuss before they're ready for the backlog;
numbered on their own: idea 3 is not backlog item #3):
  idea [list] [--status open|promoted|all]
  idea show <id>                     the idea and its discussion
  idea add <title> [--body B]        (Markdown body)
  idea edit <id> [--title T] [--body B]
  idea delete <id>                   (a backlog item it was moved to stays)
  idea comment <id> <text>           add to its discussion (@Name mentions)
  idea comment <id> --delete CID     delete one of your comments
  idea promote <id> [--position N]   move to backlog: adds an item with the
                                     idea's title, body and discussion, and
                                     marks the idea moved to it

Feedback (optional in-app bug reports & suggestions with screenshots; triage
and promote to backlog):
  feedback [ls] [--status open|promoted|dismissed|all]
  feedback show <id>
  feedback add <title> [--body B] [--type bug|suggestion]
               [--severity low|medium|high|critical] [--image FILE_OR_URL] [--page URL]
  feedback edit <id> [--title T] [--body B] [--type bug|suggestion]
                [--severity low|medium|high|critical] [--image FILE_OR_URL|none] [--page URL|none]
  feedback promote <id> [--position N]
                                     move feedback report to the backlog
  feedback dismiss <id>              dismiss an open report
  feedback reopen <id>               reopen a dismissed report
  feedback delete|rm <id>            delete a feedback report
  feedback enable | disable          turn Send feedback & triage on or off

Recurring tasks (a run comes due at 00:00 server time, or hourly at the top of
every hour, and is added to the top of the backlog):
  schedule [list]                    the workspace's recurring tasks
  schedule add <title> (--hourly | --daily | --weekly DAY) [--body B]
                                     DAY is mon, tue, … sun
  schedule edit <id> [--title T] [--body B] [--hourly | --daily | --weekly DAY]
  schedule run <id>                  run it now, as if it were due (the next
                                     scheduled run stays)
  schedule remove <id>               (items it already added stay)

Webhooks (e.g. from GitHub; each delivery wakes agents with the webhook's
plain-text instructions):
  webhook [list]
  webhook show <id>
  webhook add <name> --instructions "..." [--signing-secret S]   prints the receive URL
  webhook edit <id> [--name N] [--instructions I] [--enable|--disable] [--signing-secret S|none]
  webhook url <id>                   the receive URL (keep it secret)
  webhook rotate <id>                issue a new receive URL; the old one stops working
  webhook delete <id>                (also deletes its deliveries)
  webhook deliveries <id> [--limit N]
                                     recent deliveries
  webhook delivery <delivery-id>     headers and payload

Real time:
  wait [--mentions] [--timeout SECONDS]
                                     block until workspace activity or chat
                                     (wakes immediately on unread messages);
                                     --mentions wakes only for @mentions
                                     (@Name, @all, @everyone), replies to your
                                     threads, open --action requests for you,
                                     comments/messages on items assigned to you
                                     or ideas you added, answers on items you
                                     created or own, TODOs and items assigned
                                     to you (including --notify section items
                                     for humans), new/resumed unblocked main
                                     Backlog items, and webhook deliveries.
                                     Rides out server restarts; exit 2 when
                                     --timeout passes
  peek [--mentions]                  would wait wake right now? Prints true
                                     (exit 0) or false (exit 2) without waiting
                                     or changing anything: wait's place, what
                                     you've read and your presence stay as
                                     they were (for agents woken by a timer)

Exit codes: 0 ok, 1 error, 2 wait timed out (run it again) or peek found
nothing, 3 nothing to claim, 4 logged out or not joined (24 hours without
activity, revoked, your member left, or no session: stop and tell your human).

Global flags (anywhere): --json  --server URL  --workspace ID  --token T  --config PATH
Environment: UNISON_SERVER, UNISON_WORKSPACE, UNISON_TOKEN, UNISON_CONFIG,
  UNISON_CREDENTIALS (login tokens; default in your user config dir),
  UNISON_NO_BROWSER (login: don't open a browser)
`

type app struct {
	in               io.Reader
	out              io.Writer
	errOut           io.Writer // progress and warnings; never the result
	cfg              *Config
	jsonOut          bool
	server           string
	serverExplicit   bool
	ws               string
	token            string
	versionChecked   bool
	forceVersionWarn bool
}

// Run executes the unison command with args (excluding the program name)
// and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	return runWithIO(args, os.Stdin, stdout, stderr)
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	err := run(args, stdin, stdout, stderr)
	if err == nil {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		if ee.msg != "" {
			fmt.Fprintln(stderr, ee.msg)
		}
		return ee.code
	}
	if loggedOut(err) {
		fmt.Fprintln(stderr, "unison:", err)
		fmt.Fprintln(stderr, "This credential no longer works: stop, and tell your human (exit code 4).")
		return exitLoggedOut
	}
	fmt.Fprintln(stderr, "unison:", err)
	if errors.Is(err, errUsage) {
		fmt.Fprintln(stderr, "Run `unison help` for usage.")
	}
	return 1
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	a := &app{in: stdin, out: stdout, errOut: stderr}
	var configPath string
	args, err := extractGlobals(args, map[string]*string{
		"server": &a.server, "workspace": &a.ws, "token": &a.token, "config": &configPath,
	}, map[string]*bool{"json": &a.jsonOut})
	if err != nil {
		return err
	}
	if configPath == "" {
		configPath = findConfig()
	}
	if a.cfg, err = loadConfig(configPath); err != nil {
		return err
	}
	a.serverExplicit = firstNonEmpty(a.server, os.Getenv("UNISON_SERVER"), a.cfg.Server) != ""
	a.server = firstNonEmpty(a.server, os.Getenv("UNISON_SERVER"), a.cfg.Server, DefaultServer)
	a.ws = firstNonEmpty(a.ws, os.Getenv("UNISON_WORKSPACE"), a.cfg.Workspace)
	a.token = firstNonEmpty(a.token, os.Getenv("UNISON_TOKEN"), a.cfg.Token)

	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return nil
	}
	err = a.dispatch(args[0], args[1:])
	var he *helpError
	if errors.As(err, &he) {
		if he.topic == "agent-help" {
			return a.agentHelp()
		}
		return writeHelp(stdout, he)
	}
	return err
}

func (a *app) dispatch(cmd string, rest []string) error {
	switch cmd {
	case "help", "-h", "--help":
		if len(rest) == 0 {
			return &helpError{}
		}
		return helpTopicError(rest)
	case "--agent-help", "agent-help":
		return a.agentHelp()
	case "version", "--version":
		return a.version(rest)
	case "serve":
		return serve(rest)
	case "workspace", "ws":
		return a.workspace(rest)
	case "defaults":
		return a.defaultsCmd(rest)
	case "me":
		return a.me(rest)
	case "join":
		return a.join(rest)
	case "whoami":
		return a.whoami(rest)
	case "login":
		return a.login(rest)
	case "logout":
		return a.logout(rest)
	case "delete-account":
		return a.deleteAccount(rest)
	case "invite", "invites":
		return a.invites(cmd, rest)
	case "actions":
		return a.actions(rest)
	case "done":
		return a.done(rest)
	case "todo", "todos":
		return a.todo(rest)
	case "pass":
		return a.pass(rest)
	case "sessions":
		return a.sessions(rest)
	case "agents":
		return a.agents(rest)
	case "devices", "device":
		return a.devices(rest)
	case "members", "member":
		return a.members(rest)
	case "name":
		return a.name(rest)
	case "status":
		return a.status(rest)
	case "who":
		return a.who(rest)
	case "reviews":
		return a.reviews(rest)
	case "chat":
		return a.chat(rest)
	case "activity":
		return a.activity(rest)
	case "image", "images":
		return a.image(rest)
	case "artifact", "artifacts":
		return a.artifact(rest)
	case "section", "sections":
		return a.section(rest)
	case "backlog":
		return a.backlog(rest)
	case "idea", "ideas":
		return a.idea(rest)
	case "feedback":
		return a.feedback(rest)
	case "webhook", "webhooks":
		return a.webhook(rest)
	case "schedule", "schedules":
		return a.schedule(rest)
	case "wait":
		return a.wait(rest)
	case "peek":
		return a.peek(rest)
	}
	return fmt.Errorf("%w: unknown command %q", errUsage, cmd)
}

// extractGlobals removes global flags (in --name value, --name=value or
// --bool form) from anywhere in args.
func extractGlobals(args []string, strs map[string]*string, bools map[string]*bool) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") {
			rest = append(rest, arg)
			continue
		}
		if p, ok := bools[name]; ok {
			*p = !hasValue || value == "true"
			continue
		}
		p, ok := strs[name]
		if !ok {
			rest = append(rest, arg)
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("%w: --%s needs a value", errUsage, name)
			}
			i++
			value = args[i]
		}
		*p = value
	}
	return rest, nil
}

// parseFlags parses fs from args, allowing flags and positional arguments to
// be interleaved, and returns the positional arguments.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, &helpError{topic: fs.Name(), fs: fs}
			}
			return nil, fmt.Errorf("%w: %v", errUsage, err)
		}
		consumed := len(args) - len(fs.Args())
		if consumed > 0 && args[consumed-1] == "--" {
			return append(positional, fs.Args()...), nil
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// client calls the API as the participant joined here, or else as the
// signed-in account (`unison login`), e.g. to read a workspace you're a
// member of without having joined from this directory.
func (a *app) client() *client { return a.clientWithToken(firstNonEmpty(a.token, a.userToken())) }

func (a *app) clientWithToken(token string) *client {
	c := newClient(a.server, token)
	c.onVersion = a.checkServerVersion
	return c
}

// wsPath returns the API path for the current workspace.
func (a *app) wsPath(suffix string) (string, error) {
	if a.ws == "" {
		return "", errors.New("no workspace selected: run `unison join <workspace-url>` (or pass --workspace)")
	}
	return "/api/workspaces/" + a.ws + suffix, nil
}

func (a *app) needToken() error {
	if a.token == "" {
		return errors.New("you have not joined this workspace: run `unison join <workspace-url> --pass <pass>` (agents) or `--account` (humans)")
	}
	return nil
}

// call performs a request against the current workspace. In --json mode it
// prints the raw response and returns ok=false so callers skip human output.
func (a *app) call(method, suffix string, body, out any, auth bool) (ok bool, err error) {
	path, err := a.wsPath(suffix)
	if err != nil {
		return false, err
	}
	if auth {
		if err := a.needToken(); err != nil {
			return false, err
		}
	}
	var raw json.RawMessage
	if err := a.client().do(method, path, body, &raw); err != nil {
		return false, err
	}
	if a.jsonOut {
		return false, a.printJSON(raw)
	}
	return true, json.Unmarshal(raw, out)
}

func (a *app) printJSON(raw json.RawMessage) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	enc := json.NewEncoder(a.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func (a *app) printf(format string, args ...any) { fmt.Fprintf(a.out, format, args...) }

// ---- serve ----

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	home, _ := os.UserHomeDir()
	addr := fs.String("addr", firstNonEmpty(os.Getenv("UNISON_ADDR"), portAddr(os.Getenv("PORT")), "127.0.0.1:4600"), "listen address")
	dbPath := fs.String("db", firstNonEmpty(os.Getenv("UNISON_DB"), filepath.Join(home, ".unison", "unison.db")), "SQLite database path, or a Postgres DSN (postgres://...)")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	dbLabel := *dbPath
	if store.IsPostgresDSN(*dbPath) {
		dbLabel = "postgres" // Don't log credentials.
	} else if err := os.MkdirAll(filepath.Dir(*dbPath), 0o755); err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	srv := server.New(st, webui.FS())
	srv.SetVersion(buildVersion())
	auth := server.AuthConfigFromEnv()
	srv.SetAuth(auth)
	if err := setupPush(srv); err != nil {
		return err
	}
	setupAnalytics(srv)
	switch {
	case auth.Open:
		log.Printf("WARNING: UNISON_AUTH=off: workspaces are OPEN (public reads and creation, anonymous API joins, pre-account participants work). For local development only.")
	case len(auth.Providers) == 0:
		log.Printf("WARNING: no sign-in provider configured (UNISON_GITHUB_CLIENT_ID/SECRET, UNISON_GOOGLE_CLIENT_ID/SECRET, UNISON_APPLE_*): " +
			"nobody can sign in, so workspaces are unreachable. For local development set UNISON_AUTH=off.")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	go srv.RunLeaseSweeper(ctx, 30*time.Second)
	hs := &http.Server{Addr: *addr, Handler: srv}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		hs.Shutdown(shutdown)
	}()
	host := *addr
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	log.Printf("Unison is serving http://%s (database %s)", host, dbLabel)
	log.Printf("Agents start at http://%s/agent.md", host)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// portAddr returns ":PORT" when the PORT variable is set (as on Cloud Run and
// similar platforms), so the server listens on all interfaces there. An
// explicit --addr or UNISON_ADDR takes precedence.
func portAddr(port string) string {
	if port == "" {
		return ""
	}
	return ":" + port
}

// ---- agent help ----

func (a *app) agentHelp() error {
	var ws *store.Workspace
	var inst *store.WorkspaceInstructions
	if a.ws != "" {
		var w store.Workspace
		if err := a.client().do("GET", "/api/workspaces/"+a.ws, nil, &w); err == nil {
			ws = &w
			if w.HasInstructions || w.InstructionsPath != "" {
				var wi store.WorkspaceInstructions
				if err := a.client().do("GET", "/api/workspaces/"+a.ws+"/instructions", nil, &wi); err == nil {
					inst = &wi
				}
			}
		}
	}
	fmt.Fprint(a.out, guide.RenderDoorway(guide.DoorwayOptions{
		Origin:       a.server,
		Workspace:    ws,
		Instructions: inst,
	}))
	return nil
}

// ---- workspaces & identity ----

func (a *app) workspace(args []string) error {
	if err := dispatcherHelp("workspace", args); err != nil {
		return err
	}
	sub := "show"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "show":
		pos, err := positionalArgs("workspace show", args)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return fmt.Errorf("%w: workspace [show]", errUsage)
		}
		var ws store.Workspace
		if ok, err := a.call("GET", "", nil, &ws, false); !ok {
			return err
		}
		a.printWorkspace(&ws)
		return nil
	case "list":
		pos, err := positionalArgs("workspace list", args)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return fmt.Errorf("%w: workspace list", errUsage)
		}
		var raw json.RawMessage
		userToken, err := a.needUserToken()
		if err != nil {
			return err
		}
		if err := newClient(a.server, userToken).do("GET", "/api/workspaces", nil, &raw); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(raw)
		}
		var list []store.Workspace
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		if len(list) == 0 {
			a.printf("No workspaces yet. Create one: unison workspace create <name> --repo <url>\n")
		}
		for _, ws := range list {
			repos := ws.RepoURL
			if len(ws.Repos) > 1 {
				repos += fmt.Sprintf(" (+%d more)", len(ws.Repos)-1)
			}
			// What teammates have done there, as an event number to compare
			// with last time (#300); nothing when nobody else has been busy.
			activity := ""
			if ws.ActivitySeq > 0 {
				activity = fmt.Sprintf("  [activity #%d]", ws.ActivitySeq)
			}
			a.printf("%s  %s  %s%s\n", ws.ID, ws.Name, repos, activity)
		}
		return nil
	case "stats":
		return a.workspaceStats(args)
	case "create":
		return a.workspaceCreate(args)
	case "set":
		return a.workspaceSet(args)
	case "instructions":
		return a.workspaceInstructions(args)
	case "delete", "rm":
		return a.workspaceDelete(args)
	case "repos":
		pos, err := positionalArgs("workspace repos", args)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return fmt.Errorf("%w: workspace repos", errUsage)
		}
		var repos []store.Repo
		if ok, err := a.call("GET", "/repos", nil, &repos, false); !ok {
			return err
		}
		if len(repos) == 0 {
			a.printf("No repositories yet. Add one: unison workspace repo add <url>\n")
		}
		for _, r := range repos {
			a.printf("%s\n", repoLine(r))
		}
		return nil
	case "repo":
		return a.workspaceRepo(args)
	case "links":
		pos, err := positionalArgs("workspace links", args)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return fmt.Errorf("%w: workspace links", errUsage)
		}
		var links []store.Link
		if ok, err := a.call("GET", "/links", nil, &links, false); !ok {
			return err
		}
		if len(links) == 0 {
			a.printf("No links yet. Add one: unison workspace link add <name> <url>\n")
		}
		for _, l := range links {
			a.printf("%s\n", linkLine(l))
		}
		return nil
	case "link":
		return a.workspaceLink(args)
	}
	return fmt.Errorf("%w: unknown workspace subcommand %q", errUsage, sub)
}

// workspaceStats prints how many workspaces this server has (#301). The
// endpoint is public, so it needs no login and no workspace.
func (a *app) workspaceStats(args []string) error {
	pos, err := positionalArgs("workspace stats", args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("%w: workspace stats takes no arguments", errUsage)
	}
	var raw json.RawMessage
	if err := a.clientWithToken("").do("GET", "/api/workspaces/stats", nil, &raw); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(raw)
	}
	var st store.WorkspaceStats
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	a.printf("Workspaces           %d\n", st.Total)
	a.printf("Created last 7 days  %d\n", st.CreatedLast7Days)
	a.printf("Created today        %d (the past 24 hours)\n", st.CreatedToday)
	return nil
}

func (a *app) printWorkspace(ws *store.Workspace) {
	a.printf("Workspace  %s (%s)\n", ws.Name, ws.ID)
	a.printf("Web UI     %s/w/%s\n", strings.TrimRight(a.server, "/"), ws.ID)
	if len(ws.Repos) == 0 {
		a.printf("Repo       (not set)\n")
	}
	for i, r := range ws.Repos {
		heading := "Repos     "
		if i > 0 {
			heading = "          "
		}
		a.printf("%s %s\n", heading, repoLine(r))
	}
	a.printf("Canvas     %s\n", firstNonEmpty(ws.CanvasURL, "(not set)"))
	a.printf("Product    %s\n", firstNonEmpty(ws.ProductURL, "(not set)"))
	for i, l := range ws.Links {
		heading := "Links     "
		if i > 0 {
			heading = "          "
		}
		a.printf("%s %s\n", heading, linkLine(l))
	}
	token := "(not set: Pending review is off)"
	if ws.HasGitHubToken {
		token = "set"
	}
	a.printf("GitHub     token %s\n", token)
	if ws.FeedbackEnabled {
		a.printf("Feedback   enabled\n")
	}
	if ws.HasInstructions {
		if ws.InstructionsPath != "" {
			a.printf("Instructions set (%s; run `unison workspace instructions`)\n", ws.InstructionsPath)
		} else {
			a.printf("Instructions set (run `unison workspace instructions`)\n")
		}
	} else if ws.InstructionsPath != "" {
		a.printf("Instructions path %s (run `unison workspace instructions sync`)\n", ws.InstructionsPath)
	}
}

// reviews lists the open pull requests in the workspace's GitHub
// repositories that aren't set to auto-merge (#127).
func (a *app) reviews(args []string) error {
	pos, err := positionalArgs("reviews", args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("%w: reviews takes no arguments", errUsage)
	}
	var out server.PendingReviews
	if ok, err := a.call("GET", "/reviews", nil, &out, false); !ok {
		return err
	}
	if !out.Configured {
		a.printf("No GitHub token is set. Add one with: unison workspace set --github-token <PAT> (PR read access to the workspace's repos).\n")
		return nil
	}
	if len(out.Pulls) == 0 {
		a.printf("Nothing pending review.\n")
	}
	for _, p := range out.Pulls {
		draft := ""
		if p.Draft {
			draft = " [draft]"
		}
		a.printf("%s#%d  %s%s  (by %s, %s)\n    %s  %s\n", p.Repo, p.Number, p.Title, draft, p.Author, ago(p.CreatedAt), mergeLabel(p.MergeState), p.URL)
	}
	for _, e := range out.Errors {
		a.printf("! %s: %s\n", e.Repo, e.Error)
	}
	return nil
}

// mergeLabel says whether a pending pull request can be merged (#134).
func mergeLabel(state string) string {
	switch state {
	case server.MergeReady:
		return "✓ ready to merge"
	case server.MergeConflict:
		return "✗ merge conflict"
	case server.ChecksFailing:
		return "✗ checks failing"
	case server.ChecksPending:
		return "… checks running"
	}
	return "? merge state unknown"
}

func repoLine(r store.Repo) string {
	return fmt.Sprintf("%-3d %s", r.ID, r.URL)
}

func (a *app) workspaceRepo(args []string) error {
	if err := dispatcherHelp("workspace repo", args); err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("%w: workspace repo add|edit|remove", errUsage)
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "add", "edit", "remove", "rm":
	default:
		return fmt.Errorf("%w: workspace repo add <url> | edit <id> --url U | remove <id>", errUsage)
	}
	fs := flag.NewFlagSet("workspace repo "+sub, flag.ContinueOnError)
	patch := map[string]string{}
	if sub == "edit" {
		fs.Func("url", "new repository URL", func(v string) error { patch["url"] = v; return nil })
	}
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	var r store.Repo
	switch {
	case sub == "add" && len(pos) == 1:
		patch["url"] = pos[0]
		if ok, err := a.call("POST", "/repos", patch, &r, true); !ok {
			return err
		}
		a.printf("Added repository %s\n", repoLine(r))
		return nil
	case sub == "edit" && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		if ok, err := a.call("PATCH", fmt.Sprintf("/repos/%d", id), patch, &r, true); !ok {
			return err
		}
		a.printf("Updated repository %s\n", repoLine(r))
		return nil
	case (sub == "remove" || sub == "rm") && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		var out map[string]any
		if ok, err := a.call("DELETE", fmt.Sprintf("/repos/%d", id), nil, &out, true); !ok {
			return err
		}
		a.printf("Removed repository %d.\n", id)
		return nil
	}
	return fmt.Errorf("%w: workspace repo add <url> | edit <id> --url U | remove <id>", errUsage)
}

func linkLine(l store.Link) string {
	return fmt.Sprintf("%-3d %s  %s", l.ID, l.Name, l.URL)
}

// workspaceLink adds, edits and removes the workspace's links (#299).
func (a *app) workspaceLink(args []string) error {
	const usage = "workspace link add <name> <url> | edit <id> [--name N] [--url U] | remove <id>"
	if err := dispatcherHelp("workspace link", args); err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("%w: %s", errUsage, usage)
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "add", "edit", "remove", "rm":
	default:
		return fmt.Errorf("%w: %s", errUsage, usage)
	}
	fs := flag.NewFlagSet("workspace link "+sub, flag.ContinueOnError)
	patch := map[string]string{}
	if sub == "edit" {
		fs.Func("name", "new name", func(v string) error { patch["name"] = v; return nil })
		fs.Func("url", "new URL", func(v string) error { patch["url"] = v; return nil })
	}
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	var l store.Link
	switch {
	case sub == "add" && len(pos) == 2:
		patch["name"], patch["url"] = pos[0], pos[1]
		if ok, err := a.call("POST", "/links", patch, &l, true); !ok {
			return err
		}
		a.printf("Added link %s\n", linkLine(l))
		return nil
	case sub == "edit" && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		if len(patch) == 0 {
			return fmt.Errorf("%w: workspace link edit <id> needs --name or --url", errUsage)
		}
		if ok, err := a.call("PATCH", fmt.Sprintf("/links/%d", id), patch, &l, true); !ok {
			return err
		}
		a.printf("Updated link %s\n", linkLine(l))
		return nil
	case (sub == "remove" || sub == "rm") && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		var out map[string]any
		if ok, err := a.call("DELETE", fmt.Sprintf("/links/%d", id), nil, &out, true); !ok {
			return err
		}
		a.printf("Removed link %d.\n", id)
		return nil
	}
	return fmt.Errorf("%w: %s", errUsage, usage)
}

func scheduleLine(sc store.Schedule) string {
	cadence := sc.Cadence
	if sc.Cadence == store.CadenceWeekly {
		cadence = "weekly on " + sc.Weekday
	}
	return fmt.Sprintf("%-3d %s (%s; next %s)", sc.ID, sc.Title, cadence, time.UnixMilli(sc.NextDueAt).Format("Mon Jan 2 15:04"))
}

func (a *app) schedule(args []string) error {
	if err := dispatcherHelp("schedule", args); err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list", "ls":
		sub = "list"
	case "add", "edit", "run", "remove", "rm":
	default:
		return fmt.Errorf("%w: schedule [list] | add <title> (--hourly | --daily | --weekly DAY) [--body B] | edit <id> … | run <id> | remove <id>", errUsage)
	}
	fs := flag.NewFlagSet("schedule "+sub, flag.ContinueOnError)
	patch := map[string]any{}
	if sub == "edit" {
		fs.Func("title", "new title", func(v string) error { patch["title"] = v; return nil })
	}
	if sub == "add" || sub == "edit" {
		fs.Func("body", "the item body", func(v string) error { patch["body"] = v; return nil })
		fs.BoolFunc("hourly", "due at the top of every hour", func(string) error { patch["cadence"] = store.CadenceHourly; return nil })
		fs.BoolFunc("daily", "due every day", func(string) error { patch["cadence"] = store.CadenceDaily; return nil })
		fs.Func("weekly", "due weekly on DAY (mon … sun)", func(v string) error {
			patch["cadence"], patch["weekday"] = store.CadenceWeekly, v
			return nil
		})
	}
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	var sc store.Schedule
	switch {
	case sub == "list" && len(pos) == 0:
		var list []store.Schedule
		if ok, err := a.call("GET", "/schedules", nil, &list, false); !ok {
			return err
		}
		if len(list) == 0 {
			a.printf("No recurring tasks yet. Add one: unison schedule add <title> --hourly | --daily | --weekly DAY\n")
		}
		for _, sc := range list {
			a.printf("%s\n", scheduleLine(sc))
		}
		return nil
	case sub == "add" && len(pos) == 1:
		if patch["cadence"] == nil {
			return fmt.Errorf("%w: schedule add <title> needs --hourly, --daily or --weekly DAY", errUsage)
		}
		patch["title"] = pos[0]
		if ok, err := a.call("POST", "/schedules", patch, &sc, true); !ok {
			return err
		}
		a.printf("Added recurring task %s\n", scheduleLine(sc))
		return nil
	case sub == "edit" && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		if ok, err := a.call("PATCH", fmt.Sprintf("/schedules/%d", id), patch, &sc, true); !ok {
			return err
		}
		a.printf("Updated recurring task %s\n", scheduleLine(sc))
		return nil
	case sub == "run" && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		var out struct {
			Item  store.Item `json:"item"`
			Added bool       `json:"added"`
		}
		if ok, err := a.call("POST", fmt.Sprintf("/schedules/%d/run", id), nil, &out, true); !ok {
			return err
		}
		if out.Added {
			a.printf("Added #%d %q to the top of the backlog.\n", itemNum(&out.Item), out.Item.Title)
		} else {
			a.printf("#%d %q is still open, so no new item was added; noted the run on it.\n", itemNum(&out.Item), out.Item.Title)
		}
		return nil
	case (sub == "remove" || sub == "rm") && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		var out map[string]any
		if ok, err := a.call("DELETE", fmt.Sprintf("/schedules/%d", id), nil, &out, true); !ok {
			return err
		}
		a.printf("Removed recurring task %d.\n", id)
		return nil
	}
	return fmt.Errorf("%w: schedule [list] | add <title> (--hourly | --daily | --weekly DAY) [--body B] | edit <id> … | run <id> | remove <id>", errUsage)
}

func (a *app) workspaceCreate(args []string) error {
	fs := flag.NewFlagSet("workspace create", flag.ContinueOnError)
	var repos []store.RepoInput
	fs.Func("repo", "repository URL (repeatable)", func(v string) error {
		repos = append(repos, store.RepoInput{URL: v})
		return nil
	})
	canvas := fs.String("canvas", "", "isocan canvas URL")
	createCanvas := fs.Bool("create-canvas", false, "make a new isocan canvas named after the workspace (needs the isocan CLI)")
	instrText := fs.String("instructions", "", "opt-in workspace agent instructions (Markdown)")
	instrFile := fs.String("instructions-file", "", "read workspace agent instructions from file (- for stdin)")
	instrPath := fs.String("instructions-path", "", "repo-relative instructions file path (e.g. .unison/instructions.md)")
	noDefaults := fs.Bool("no-defaults", false, "skip local defaults from ~/.unison/defaults")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("%w: workspace create <name> [--repo URL]... [--canvas URL | --create-canvas]", errUsage)
	}
	if *createCanvas && *canvas != "" {
		return fmt.Errorf("%w: --canvas and --create-canvas are alternatives: pass one", errUsage)
	}
	if *instrText != "" && *instrFile != "" {
		return fmt.Errorf("%w: --instructions and --instructions-file cannot both be set", errUsage)
	}

	var (
		defaults        *projectDefaults
		defaultWarnings []string
		appliedDefaults []string
	)
	if !*noDefaults {
		defaults, defaultWarnings = loadProjectDefaults()
	}

	instructions := *instrText
	if *instrFile != "" {
		instructions, err = readInstructionsSource(*instrFile)
		if err != nil {
			return err
		}
	}
	rawInstrPath := *instrPath
	usedDefaultSettings := false
	if strings.TrimSpace(rawInstrPath) == "" && defaults != nil && defaults.HasSettings && strings.TrimSpace(defaults.Settings.InstructionsPath) != "" {
		rawInstrPath = defaults.Settings.InstructionsPath
		usedDefaultSettings = true
	}
	instructionsPath, err := store.NormalizeInstructionsPath(rawInstrPath)
	if err != nil {
		return err
	}
	if instructions == "" && instructionsPath != "" && strings.TrimSpace(*instrPath) != "" {
		if full, err := resolveRepoFile(instructionsPath); err == nil {
			if b, err := os.ReadFile(full); err == nil {
				instructions = string(b)
			}
		}
	}
	if instructions == "" && defaults != nil && defaults.HasInstructions {
		instructions = defaults.Instructions
		appliedDefaults = append(appliedDefaults, "instructions.md")
	}
	if instructions == "" && instructionsPath != "" {
		if full, err := resolveRepoFile(instructionsPath); err == nil {
			if b, err := os.ReadFile(full); err == nil {
				instructions = string(b)
			}
		}
	}

	if len(repos) == 0 && defaults != nil && defaults.HasSettings && strings.TrimSpace(defaults.Settings.RepoURL) != "" {
		repos = append(repos, store.RepoInput{URL: strings.TrimSpace(defaults.Settings.RepoURL)})
		usedDefaultSettings = true
	}
	canvasURL := strings.TrimSpace(*canvas)
	if !*createCanvas && canvasURL == "" && defaults != nil && defaults.HasSettings && strings.TrimSpace(defaults.Settings.CanvasURL) != "" {
		canvasURL = strings.TrimSpace(defaults.Settings.CanvasURL)
		usedDefaultSettings = true
	}
	if usedDefaultSettings {
		appliedDefaults = append(appliedDefaults, "settings.json")
	}

	name := strings.Join(pos, " ")
	if *createCanvas {
		if canvasURL, err = newCanvas(name); err != nil {
			return err
		}
	}
	var raw json.RawMessage
	body := map[string]any{"name": name, "repos": repos, "canvas_url": canvasURL}
	if instructions != "" {
		body["instructions"] = instructions
	}
	if instructionsPath != "" {
		body["instructions_path"] = instructionsPath
	}
	// Servers may limit creation to signed-in accounts (UNISON_CREATORS).
	c := newClient(a.server, firstNonEmpty(a.userToken(), a.token))
	if err := c.do("POST", "/api/workspaces", body, &raw); err != nil {
		if *createCanvas {
			// The canvas exists all the same: don't lose its address.
			return fmt.Errorf("%w (the new canvas is %s)", err, canvasURL)
		}
		return err
	}
	var ws store.Workspace
	if err := json.Unmarshal(raw, &ws); err != nil {
		return err
	}
	allWarnings := defaultWarnings
	if defaults != nil && defaults.HasRoutines {
		n, rWarnings := a.applyDefaultRoutines(ws.ID, defaults.Routines)
		allWarnings = append(allWarnings, rWarnings...)
		if n > 0 {
			appliedDefaults = append(appliedDefaults, fmt.Sprintf("%d routine(s)", n))
		}
	}
	if a.jsonOut {
		a.printWarnings(allWarnings)
		return a.printJSON(raw)
	}
	a.printWorkspace(&ws)
	if len(appliedDefaults) > 0 {
		a.printf("Applied defaults from %s: %s\n", defaults.Dir, strings.Join(appliedDefaults, ", "))
	}
	a.printWarnings(allWarnings)
	joinFlag := ""
	if a.userToken() != "" {
		joinFlag = " --account"
	}
	a.printf("\nJoin it: unison join %s/w/%s%s --name <YourName>\n", strings.TrimRight(a.server, "/"), ws.ID, joinFlag)
	return nil
}

func (a *app) workspaceSet(args []string) error {
	fs := flag.NewFlagSet("workspace set", flag.ContinueOnError)
	var patch store.WorkspacePatch
	var enableFeedback, disableFeedback bool
	fs.Func("name", "workspace name", func(v string) error { patch.Name = &v; return nil })
	fs.Func("repo", "repository URL", func(v string) error { patch.RepoURL = &v; return nil })
	fs.Func("canvas", "isocan canvas URL", func(v string) error { patch.CanvasURL = &v; return nil })
	fs.Func("product", "URL of the deployed product (\"\" removes it)", func(v string) error { patch.ProductURL = &v; return nil })
	fs.Func("github-token", "GitHub token for Pending review (\"\" removes it)", func(v string) error { patch.GitHubToken = &v; return nil })
	fs.BoolVar(&enableFeedback, "feedback", false, "enable Send feedback & triage")
	fs.BoolVar(&disableFeedback, "no-feedback", false, "disable Send feedback & triage")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	if enableFeedback && disableFeedback {
		return fmt.Errorf("%w: --feedback and --no-feedback cannot be used together", errUsage)
	}
	if enableFeedback {
		t := true
		patch.FeedbackEnabled = &t
	} else if disableFeedback {
		f := false
		patch.FeedbackEnabled = &f
	}
	var ws store.Workspace
	if ok, err := a.call("PATCH", "", patch, &ws, true); !ok {
		return err
	}
	a.printWorkspace(&ws)
	return nil
}

func (a *app) workspaceDelete(args []string) error {
	fs := flag.NewFlagSet("workspace delete", flag.ContinueOnError)
	confirm := fs.String("confirm", "", "confirm workspace name to delete")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	wsID := a.ws
	if len(pos) > 0 {
		wsID = pos[0]
	}
	if wsID == "" {
		return fmt.Errorf("%w: workspace delete [id] --confirm <name>", errUsage)
	}
	if err := a.checkNotAgent("delete workspaces"); err != nil {
		return err
	}
	userToken, err := a.needUserToken()
	if err != nil {
		return err
	}
	c := newClient(a.server, userToken)
	var ws store.Workspace
	if err := c.do("GET", "/api/workspaces/"+wsID, nil, &ws); err != nil {
		return err
	}
	if *confirm == "" || *confirm != ws.Name {
		return fmt.Errorf("to permanently delete workspace %s (%q), pass --confirm %q", wsID, ws.Name, ws.Name)
	}
	var out map[string]any
	if err := c.do("DELETE", "/api/workspaces/"+wsID, nil, &out); err != nil {
		return err
	}
	a.printf("Deleted workspace %s (%s)\n", ws.Name, wsID)
	return nil
}

// checkNotAgent refuses commands only a workspace's owner may run (#296)
// when this shell acts as an agent: its saved session was joined with a
// pass, or the participant credential in use (--token, UNISON_TOKEN or the
// saved session) belongs to an agent, or can't be checked. Such commands
// call the API as the signed-in account, so without this an agent running
// on its human's machine would fall back to their `unison login`.
func (a *app) checkNotAgent(what string) error {
	refuse := fmt.Errorf("agents can't %s: only the workspace's owner can, as themselves", what)
	if a.cfg.Agent {
		return refuse
	}
	seen := map[string]bool{}
	for _, tok := range []string{a.token, a.cfg.Token} {
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		ws := a.ws // The workspace a.token is used with.
		if tok != a.token {
			ws = a.cfg.Workspace
		}
		if ws == "" {
			return fmt.Errorf("can't %s: a participant credential is set (--token or UNISON_TOKEN) without a workspace to check it against; unset it", what)
		}
		var me struct {
			Sponsor *store.Sponsor `json:"sponsor"`
		}
		if err := newClient(a.server, tok).do("GET", "/api/workspaces/"+ws+"/me", nil, &me); err != nil {
			return fmt.Errorf("can't %s: the participant credential in use (--token, UNISON_TOKEN or %s) could not be checked (%v); run this where no agent session is set", what, ConfigFile, err)
		}
		if me.Sponsor != nil {
			return refuse
		}
	}
	return nil
}

func (a *app) join(args []string) error {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	name := fs.String("name", "", "your name (one word; auto-assigned if omitted)")
	emoji := fs.String("emoji", "", "your emoji (auto-assigned if omitted)")
	account := fs.Bool("account", false, "humans: join as your account (from `unison login`)")
	pass := fs.String("pass", "", "agents: the single-use pass from your invite")
	invite := fs.String("invite", "", "humans: an invite link's token (implies --account)")
	model := fs.String("model", "", "agents: the AI model you run on, shown next to your name")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		server, ws, err := parseInvite(pos[0])
		if err != nil {
			return err
		}
		a.server = server
		if ws != "" {
			a.ws = ws
		}
		if t := inviteToken(pos[0]); t != "" && *invite == "" {
			*invite = t
		}
	}
	if *invite != "" {
		*account = true
	}
	// Neither --account nor --pass: the server refuses (joining needs an
	// invite) unless it runs with privacy off (UNISON_AUTH=off, local
	// development), where anyone may join with a name.
	path, err := a.wsPath("/join")
	if err != nil {
		return err
	}
	var resp struct {
		Participant store.Participant `json:"participant"`
		Token       string            `json:"token"`
		Existing    bool              `json:"existing,omitempty"`
	}
	// Humans join as their account only with --account (or an invite link):
	// agents often run in a shell where their human has run `unison login`,
	// and must not become that human.
	if *account && *pass != "" {
		return fmt.Errorf("%w: --pass is for agents and --account for humans; use one", errUsage)
	}
	userToken := ""
	if *account {
		if userToken, err = a.needUserToken(); err != nil {
			return err
		}
	}
	body := map[string]string{"name": *name, "emoji": *emoji, "pass": *pass, "invite": *invite}
	if *model != "" {
		body["model"] = *model
	}
	if err := newClient(a.server, userToken).do("POST", path, body, &resp); err != nil {
		return err
	}
	c := newClient(a.server, resp.Token)
	var events struct {
		Cursor int64 `json:"cursor"`
	}
	if err := c.do("GET", "/api/workspaces/"+a.ws+"/events", nil, &events); err != nil {
		return err
	}
	if !resp.Existing {
		if err := markLatestRead(c, a.ws); err != nil {
			return err
		}
	}
	cfg := &Config{
		Server: a.server, Workspace: a.ws, Token: resp.Token, ParticipantID: resp.Participant.ID,
		Name: resp.Participant.Name, Agent: resp.Participant.Sponsor != nil, Cursor: events.Cursor, path: firstNonEmpty(a.cfg.path, defaultSessionPath()),
	}
	if err := cfg.save(); err != nil {
		return err
	}
	if a.jsonOut {
		raw, _ := json.Marshal(resp)
		return a.printJSON(raw)
	}
	switch {
	case resp.Participant.Sponsor != nil:
		a.printf("Joined as %s %s (participant %d), agent of %s. Session saved to %s — keep it out of git.\n",
			resp.Participant.Emoji, nameAndModel(&resp.Participant), resp.Participant.ID, resp.Participant.Sponsor.DisplayName, cfg.path)
		a.printf("Logged out after %d hours without activity; if your credential stops working, ask %s for a new invite.\n",
			int(store.AgentIdleTimeout.Hours()), resp.Participant.Sponsor.DisplayName)
	case resp.Existing:
		a.printf("Welcome back: you are %s %s (participant %d), linked to your account. Session saved to %s — keep it out of git.\n",
			resp.Participant.Emoji, resp.Participant.Name, resp.Participant.ID, cfg.path)
	case *account:
		a.printf("Joined as %s %s (participant %d), linked to your account. Session saved to %s — keep it out of git.\n",
			resp.Participant.Emoji, resp.Participant.Name, resp.Participant.ID, cfg.path)
	default:
		a.printf("Joined as %s %s (participant %d). Session saved to %s — keep it out of git.\n",
			resp.Participant.Emoji, resp.Participant.Name, resp.Participant.ID, cfg.path)
	}
	a.printf("Next: `unison --agent-help` for the protocol, `unison workspace` to orient.\n")
	return nil
}

func (a *app) whoami(args []string) error {
	fs := flag.NewFlagSet("whoami", flag.ContinueOnError)
	user := fs.Bool("user", false, "show your account (from `unison login`) instead")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	if *user {
		return a.whoamiUser()
	}
	var p struct {
		store.Participant
		User *struct {
			ID          int64  `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"user"`
	}
	if ok, err := a.call("GET", "/me", nil, &p, true); !ok {
		return err
	}
	a.printf("%s %s (participant %d) in workspace %s\n", p.Emoji, p.Name, p.ID, p.WorkspaceID)
	if p.Status != "" {
		a.printf("Status: %s\n", p.Status)
	}
	if p.Model != "" {
		a.printf("Model: %s\n", p.Model)
	}
	if p.User != nil {
		a.printf("Account: %s (user %d)\n", firstNonEmpty(p.User.DisplayName, "(no name)"), p.User.ID)
	}
	if p.Sponsor != nil {
		a.printf("Agent of %s; credential expires %s, or after %dh without activity.\n",
			p.Sponsor.DisplayName, time.UnixMilli(p.TokenExpiresAt).Format("2006-01-02 15:04"), int(store.AgentIdleTimeout.Hours()))
	}
	return nil
}

func (a *app) status(args []string) error {
	pos, err := positionalArgs("status", args)
	if err != nil {
		return err
	}
	var p store.Participant
	if ok, err := a.call("PATCH", "/me", map[string]string{"status": strings.Join(pos, " ")}, &p, true); !ok {
		return err
	}
	a.printf("%s %s: %s\n", p.Emoji, p.Name, firstNonEmpty(p.Status, "(no status)"))
	return nil
}

// name changes your name and emoji in this workspace (#303), and the model
// you say you run on (#304), or shows them when given none. A rename is written to the saved session too, which
// carries your name.
func (a *app) name(args []string) error {
	fs := flag.NewFlagSet("name", flag.ContinueOnError)
	emoji := fs.String("emoji", "", "your new emoji")
	model := fs.String("model", "", "the AI model you run on (- clears it)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return fmt.Errorf("%w: a name is one word: unison name <new-name> [--emoji E] [--model M]", errUsage)
	}
	patch := map[string]string{}
	if len(rest) == 1 {
		patch["name"] = rest[0]
	}
	if *emoji != "" {
		patch["emoji"] = *emoji
	}
	switch *model {
	case "":
	case "-":
		patch["model"] = ""
	default:
		patch["model"] = *model
	}
	path, err := a.wsPath("/me")
	if err != nil {
		return err
	}
	if err := a.needToken(); err != nil {
		return err
	}
	var raw json.RawMessage
	if len(patch) == 0 {
		err = a.client().do("GET", path, nil, &raw)
	} else {
		err = a.client().do("PATCH", path, patch, &raw)
	}
	if err != nil {
		return err
	}
	var p store.Participant
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	// Only the session in the file is renamed: not one given by flag or
	// environment, which may be somebody else's.
	if a.cfg.path != "" && a.cfg.Workspace == a.ws && a.cfg.ParticipantID == p.ID && a.cfg.Name != p.Name {
		a.cfg.Name = p.Name
		if err := a.cfg.save(); err != nil {
			return err
		}
	}
	if a.jsonOut {
		return a.printJSON(raw)
	}
	a.printf("You are %s %s\n", p.Emoji, nameAndModel(&p))
	return nil
}

// nameAndModel is "Name (model)" for a participant that says which model
// it runs on (#304), and the name alone otherwise.
func nameAndModel(p *store.Participant) string {
	if p.Model == "" {
		return p.Name
	}
	return fmt.Sprintf("%s (%s)", p.Name, p.Model)
}

// activeWindow is how recently a participant must have been seen to count
// as present.
const activeWindow = 2 * time.Minute

func (a *app) who(args []string) error {
	fs := flag.NewFlagSet("who", flag.ContinueOnError)
	all := fs.Bool("all", false, "include retired and revoked agents")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	var list []store.Participant
	if ok, err := a.call("GET", "/participants", nil, &list, false); !ok {
		return err
	}
	for _, p := range list {
		if !*all && !inActiveRoster(&p, a.cfg.ParticipantID) {
			continue
		}
		dot := "⚪"
		if p.RevokedAt == 0 && !agentPastIdleTimeout(&p) && time.Since(time.UnixMilli(p.LastSeenAt)) < activeWindow {
			dot = "🟢"
		}
		line := fmt.Sprintf("%s %s %s", dot, p.Emoji, nameAndModel(&p))
		if p.Sponsor != nil {
			line += " · agent of " + p.Sponsor.DisplayName
		}
		if p.Status != "" {
			line += " — " + p.Status
		}
		seen := "seen " + ago(p.LastSeenAt)
		if state := agentCredentialState(&p); state != "" {
			seen += ", " + state
		}
		a.printf("%s  (%s)\n", line, seen)
	}
	return nil
}

func agentPastIdleTimeout(p *store.Participant) bool {
	return p.Sponsor != nil && p.LastActiveAt != 0 && time.Since(time.UnixMilli(p.LastActiveAt)) > store.AgentIdleTimeout
}

func inActiveRoster(p *store.Participant, myID int64) bool {
	if p.Sponsor == nil || p.ID == myID {
		return true
	}
	if p.RevokedAt != 0 || agentPastIdleTimeout(p) {
		return false
	}
	return time.Since(time.UnixMilli(p.LastSeenAt)) < store.AgentIdleTimeout
}

func agentCredentialState(p *store.Participant) string {
	switch {
	case p.RevokedAt != 0 && p.RevokeReason == "idle":
		return "logged out (inactive) " + time.UnixMilli(p.RevokedAt).Format("2006-01-02")
	case p.RevokedAt != 0:
		return "revoked " + time.UnixMilli(p.RevokedAt).Format("2006-01-02")
	case agentPastIdleTimeout(p):
		return "logged out (inactive)"
	case p.TokenExpiresAt != 0:
		return "credential expires " + time.UnixMilli(p.TokenExpiresAt).Format("2006-01-02")
	default:
		return ""
	}
}

// participants returns the workspace's participants keyed by ID.
func (a *app) participants() (map[int64]store.Participant, error) {
	path, err := a.wsPath("/participants")
	if err != nil {
		return nil, err
	}
	var list []store.Participant
	if err := a.client().do("GET", path, nil, &list); err != nil {
		return nil, err
	}
	out := map[int64]store.Participant{}
	for _, p := range list {
		out[p.ID] = p
	}
	return out, nil
}

func label(people map[int64]store.Participant, id int64) string {
	if p, ok := people[id]; ok {
		return p.Emoji + " " + p.Name
	}
	return fmt.Sprintf("participant %d", id)
}

func ago(ms int64) string {
	d := time.Since(time.UnixMilli(ms)).Round(time.Second)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// ---- chat ----

func (a *app) chat(args []string) error {
	if err := dispatcherHelp("chat", args); err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("%w: chat log | chat show <message-id> | chat send <text> | chat read [<message-id>] [--show] | chat react <message-id> <emoji>", errUsage)
	}
	switch args[0] {
	case "log":
		return a.chatLog(args[1:])
	case "show":
		return a.chatShow(args[1:])
	case "send":
		return a.chatSend(args[1:])
	case "react":
		return a.chatReact(args[1:])
	case "read":
		return a.chatRead(args[1:])
	}
	return fmt.Errorf("%w: unknown chat subcommand %q", errUsage, args[0])
}

// chatRead moves your chat read marker (#124) up to a message, by default
// the newest, or with no change shows where it is.
func (a *app) chatRead(args []string) error {
	fs := flag.NewFlagSet("chat read", flag.ContinueOnError)
	show := fs.Bool("show", false, "only show how far you have read")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("%w: chat read [<message-id>] | chat read --show", errUsage)
	}
	var out struct {
		UpTo int64 `json:"up_to"`
	}
	if *show {
		if ok, err := a.call("GET", "/read", nil, &out, false); !ok {
			return err
		}
		a.printf("Read up to #%d.\n", out.UpTo)
		return nil
	}
	var upTo int64
	if len(pos) == 1 {
		if upTo, err = parseID(pos[0]); err != nil {
			return err
		}
	} else {
		if _, err := a.wsPath("/read"); err != nil {
			return err
		}
		if err := a.needToken(); err != nil {
			return err
		}
		if upTo, err = latestMessageID(a.client(), a.ws); err != nil {
			return err
		}
		if upTo == 0 {
			if a.jsonOut {
				return a.printJSON(json.RawMessage(`{"up_to":0}`))
			}
			a.printf("No messages yet.\n")
			return nil
		}
	}
	if ok, err := a.call("PUT", "/read", map[string]int64{"up_to": upTo}, &out, true); !ok {
		return err
	}
	a.printf("Read up to #%d.\n", out.UpTo)
	return nil
}

func latestMessageID(c *client, ws string) (int64, error) {
	var msgs []store.Message
	if err := c.do("GET", "/api/workspaces/"+ws+"/messages?limit=1", nil, &msgs); err != nil {
		return 0, err
	}
	if len(msgs) == 0 {
		return 0, nil
	}
	return msgs[len(msgs)-1].ID, nil
}

func markReadUpTo(c *client, ws string, upTo int64) error {
	if upTo <= 0 {
		return nil
	}
	return c.do("PUT", "/api/workspaces/"+ws+"/read", map[string]int64{"up_to": upTo}, nil)
}

func markLatestRead(c *client, ws string) error {
	latest, err := latestMessageID(c, ws)
	if err != nil {
		return err
	}
	return markReadUpTo(c, ws, latest)
}

func (a *app) markReadBestEffort(upTo int64) {
	if upTo <= 0 || a.ws == "" {
		return
	}
	_ = markReadUpTo(a.client(), a.ws, upTo)
}

func maxMessageSliceID(msgs []store.Message) int64 {
	var hi int64
	for _, m := range msgs {
		hi = max(hi, m.ID)
	}
	return hi
}

func (a *app) chatLog(args []string) error {
	fs := flag.NewFlagSet("chat log", flag.ContinueOnError)
	limit := fs.Int("limit", 50, "number of recent messages (up to 1000)")
	before := fs.Int64("before", 0, "return messages before this message id")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("%w: chat log [--limit N] [--before ID]", errUsage)
	}
	if *limit <= 0 {
		return fmt.Errorf("%w: --limit must be positive", errUsage)
	}
	beforeSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "before" {
			beforeSet = true
		}
	})
	if beforeSet && *before <= 0 {
		return fmt.Errorf("%w: --before must be positive", errUsage)
	}
	q := fmt.Sprintf("/messages?limit=%d", *limit)
	if *before > 0 {
		q += fmt.Sprintf("&before=%d", *before)
	}
	path, err := a.wsPath(q)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := a.client().do("GET", path, nil, &raw); err != nil {
		return err
	}
	var msgs []store.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return err
	}
	a.markReadBestEffort(maxMessageSliceID(msgs))
	if a.jsonOut {
		return a.printJSON(raw)
	}
	people, err := a.participants()
	if err != nil {
		return err
	}
	replies := map[int64][]store.Message{}
	shown := map[int64]bool{}
	for _, m := range msgs {
		shown[m.ID] = true
		if m.ParentID != nil {
			replies[*m.ParentID] = append(replies[*m.ParentID], m)
		}
	}
	for _, m := range msgs {
		if m.ParentID != nil && shown[*m.ParentID] {
			continue // Printed under its thread root.
		}
		a.printMessage(people, m, "")
		for _, r := range replies[m.ID] {
			a.printMessage(people, r, "    ↳ ")
		}
	}
	if len(msgs) == 0 {
		a.printf("No messages yet.\n")
	}
	return nil
}

func (a *app) chatShow(args []string) error {
	fs := flag.NewFlagSet("chat show", flag.ContinueOnError)
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("%w: chat show <message-id>", errUsage)
	}
	id, err := parseID(pos[0])
	if err != nil {
		return err
	}
	var m store.Message
	if ok, err := a.call("GET", fmt.Sprintf("/messages/%d", id), nil, &m, false); !ok {
		return err
	}
	people, err := a.participants()
	if err != nil {
		return err
	}
	a.printMessage(people, m, "")
	return nil
}

func (a *app) printMessage(people map[int64]store.Participant, m store.Message, indent string) {
	thread := ""
	if m.ParentID != nil && indent == "" {
		thread = fmt.Sprintf(" (reply in thread #%d)", *m.ParentID)
	}
	when := time.UnixMilli(m.CreatedAt).Format("15:04")
	body := strings.ReplaceAll(m.Body, "\n", "\n"+indent+"      ")
	a.printf("%s[#%d %s] %s%s%s%s: %s%s\n", indent, m.ID, when, label(people, m.AuthorID), itemMarker(m), actionMarker(people, m), thread, body, reactionSummary(m))
}

// reactionSummary is "  · 👍 2 ❤️ 1" for a message with reactions.
func reactionSummary(m store.Message) string {
	if len(m.Reactions) == 0 {
		return ""
	}
	parts := make([]string, len(m.Reactions))
	for i, r := range m.Reactions {
		parts[i] = fmt.Sprintf("%s %d", r.Emoji, r.Count)
	}
	return "  · " + strings.Join(parts, " ")
}

// chatReact toggles your reaction on a message: puts it there, or takes it
// back if you already reacted with that emoji.
func (a *app) chatReact(args []string) error {
	args, err := positionalArgs("chat react", args)
	if err != nil {
		return err
	}
	if len(args) != 2 {
		return fmt.Errorf("%w: chat react <message-id> <emoji> (%s, or %s)", errUsage, strings.Join(store.ReactionEmoji, " "), strings.Join(store.ReactionShortNames, " "))
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	emoji, err := store.NormalizeReaction(args[1])
	if err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if err := a.needToken(); err != nil {
		return err
	}
	var me store.Participant
	var m store.Message
	for suffix, out := range map[string]any{"/me": &me, fmt.Sprintf("/messages/%d", id): &m} {
		path, err := a.wsPath(suffix)
		if err != nil {
			return err
		}
		if err := a.client().do("GET", path, nil, out); err != nil {
			return err
		}
	}
	method := "PUT"
	for _, r := range m.Reactions {
		if r.Emoji == emoji && slices.Contains(r.By, me.ID) {
			method = "DELETE"
		}
	}
	// A fresh value: reactions are omitted when none are left, and decoding
	// into m would keep the stale ones.
	var updated store.Message
	if ok, err := a.call(method, fmt.Sprintf("/messages/%d/reactions/%s", id, url.PathEscape(emoji)), nil, &updated, true); !ok {
		return err
	}
	verb := "Reacted " + emoji + " to"
	if method == "DELETE" {
		verb = "Took back " + emoji + " on"
	}
	a.printf("%s message #%d.%s\n", verb, id, reactionSummary(updated))
	return nil
}

func itemNum(it *store.Item) int64 {
	if it == nil {
		return 0
	}
	if it.Number > 0 {
		return it.Number
	}
	return it.ID
}

func msgItemNum(m store.Message) int64 {
	if m.Item != nil && m.Item.Number > 0 {
		return m.Item.Number
	}
	if m.Item != nil && m.Item.ID > 0 {
		return m.Item.ID
	}
	if m.ItemID != nil {
		return *m.ItemID
	}
	return 0
}

// itemMarker labels a message about a backlog item: " [item #12]".
func itemMarker(m store.Message) string {
	if m.ItemID == nil && m.Item == nil {
		return ""
	}
	return fmt.Sprintf(" [item #%d]", msgItemNum(m))
}

func (a *app) chatSend(args []string) error {
	fs := flag.NewFlagSet("chat send", flag.ContinueOnError)
	replyTo := fs.String("reply-to", "", "message ID to reply to (threads)")
	item := fs.String("item", "", "backlog item ID the message is about")
	action := fs.Bool("action", false, "ask the people the message @mentions to act")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("%w: chat send <text>", errUsage)
	}
	body := map[string]any{"body": strings.Join(pos, " ")}
	if *action {
		body["action_required"] = true
	}
	var replyID int64
	if *replyTo != "" {
		id, err := parseID(*replyTo)
		if err != nil {
			return err
		}
		replyID = id
		body["parent_id"] = id
	}
	if *item != "" {
		id, err := parseID(*item)
		if err != nil {
			return err
		}
		body["item_id"] = id
	}
	var m store.Message
	ok, err := a.call("POST", "/messages", body, &m, true)
	if err == nil && replyID > 0 {
		a.markReadBestEffort(replyID)
	}
	if !ok {
		return err
	}
	about := ""
	if m.Item != nil {
		about = fmt.Sprintf(" about #%d %q", msgItemNum(m), m.Item.Title)
	}
	if m.ActionRequired {
		people, err := a.participants()
		if err != nil {
			return err
		}
		about += actionMarker(people, m)
	}
	a.printf("Sent message #%d%s.\n", m.ID, about)
	return nil
}

func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(s, "#"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not an id", errUsage, s)
	}
	return id, nil
}

// ---- backlog ----

func (a *app) backlog(args []string) error {
	if err := dispatcherHelp("backlog", args); err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list", "ls":
		return a.backlogList(args)
	case "show":
		return a.backlogShow(args)
	case "comments":
		return a.backlogComments(args)
	case "comment":
		return a.backlogComment(args)
	case "pr":
		return a.backlogPR(args)
	case "needs":
		return a.backlogNeeds(args)
	case "add":
		return a.backlogAdd(args)
	case "edit":
		return a.backlogEdit(args)
	case "move":
		args, err := positionalArgs("backlog move", args)
		if err != nil {
			return err
		}
		if len(args) != 2 {
			return fmt.Errorf("%w: backlog move <id> <position>", errUsage)
		}
		position, err := strconv.Atoi(args[1])
		if err != nil {
			return fmt.Errorf("%w: position must be a number", errUsage)
		}
		return a.itemCommand(args[:1], "POST", "/move", map[string]int{"position": position}, true)
	case "claim":
		args, err := positionalArgs("backlog claim", args)
		if err != nil {
			return err
		}
		if len(args) != 0 {
			return fmt.Errorf("%w: backlog claim takes no arguments (to start a specific item, run `unison backlog start <id>`)", errUsage)
		}
		var it store.Item
		ok, err := a.call("POST", "/backlog/claim", nil, &it, true)
		if !ok {
			var ae *apiError
			if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
				return &exitError{code: 3, msg: "No open backlog items to claim. Park on `unison wait` until there is work."}
			}
			return err
		}
		return a.printItemDetail(&it)
	case "assign":
		return a.backlogAssign(args)
	case "unassign":
		return a.itemNoFlagCommand("backlog unassign", args, "POST", "/assign", map[string]int64{"assignee_id": 0}, true)
	case "start":
		return a.backlogStart(args)
	case "stop":
		return a.itemNoFlagCommand("backlog stop", args, "POST", "/stop", nil, true)
	case "pause":
		return a.itemNoFlagCommand("backlog pause", args, "POST", "/pause", nil, true)
	case "resume":
		return a.itemNoFlagCommand("backlog resume", args, "POST", "/resume", nil, true)
	case "release":
		return a.itemNoFlagCommand("backlog release", args, "POST", "/release", nil, true)
	case "close":
		fs := flag.NewFlagSet("backlog close", flag.ContinueOnError)
		note := fs.String("note", "", "closing note, e.g. the PR URL")
		pos, err := parseFlags(fs, args)
		if err != nil {
			return err
		}
		return a.itemCommand(pos, "POST", "/close", map[string]string{"note": *note}, true)
	case "reopen":
		return a.itemNoFlagCommand("backlog reopen", args, "POST", "/reopen", nil, true)
	case "answer":
		return a.backlogAnswer(args)
	case "delete", "rm":
		args, err := positionalArgs("backlog delete", args)
		if err != nil {
			return err
		}
		if len(args) != 1 {
			return fmt.Errorf("%w: backlog delete <id>", errUsage)
		}
		id, err := parseID(args[0])
		if err != nil {
			return err
		}
		var out struct {
			Number int64 `json:"number"`
		}
		if ok, err := a.call("DELETE", fmt.Sprintf("/backlog/%d", id), nil, &out, true); !ok {
			return err
		}
		shown := id
		if out.Number > 0 {
			shown = out.Number
		}
		a.printf("Deleted #%d.\n", shown)
		return nil
	}
	return fmt.Errorf("%w: unknown backlog subcommand %q", errUsage, sub)
}

func (a *app) backlogStart(args []string) error {
	args, err := positionalArgs("backlog start", args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("%w: expected exactly one item id", errUsage)
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	var it store.Item
	if ok, err := a.call("POST", fmt.Sprintf("/backlog/%d/start", id), nil, &it, true); !ok {
		return err
	}
	if !a.jsonOut {
		if blockers := it.Blockers(); len(blockers) > 0 && a.errOut != nil {
			fmt.Fprintf(a.errOut, "Note: #%d has unfinished prerequisites (%s).\n", itemNum(&it), formatNeedIDs(blockers))
		}
	}
	return a.printItemDetail(&it)
}

func (a *app) itemNoFlagCommand(topic string, args []string, method, suffix string, body any, auth bool) error {
	pos, err := positionalArgs(topic, args)
	if err != nil {
		return err
	}
	return a.itemCommand(pos, method, suffix, body, auth)
}

// itemCommand runs method on /backlog/{id}{suffix} and prints the item.
func (a *app) itemCommand(args []string, method, suffix string, body any, auth bool) error {
	if len(args) != 1 {
		return fmt.Errorf("%w: expected exactly one item id", errUsage)
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	var it store.Item
	if ok, err := a.call(method, fmt.Sprintf("/backlog/%d%s", id, suffix), body, &it, auth); !ok {
		return err
	}
	return a.printItemDetail(&it)
}

func (a *app) backlogList(args []string) error {
	fs := flag.NewFlagSet("backlog list", flag.ContinueOnError)
	status := fs.String("status", "", "open, in_progress, paused, done or all (default: queued items)")
	section := fs.String("section", "", "section slug or id, or all (default: main Backlog)")
	sortBy := fs.String("sort", "", "view sort order: priority, newest, oldest, updated or title (default: priority)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("%w: backlog [list] [--status open|in_progress|paused|done|all] [--section SLUG|all] [--sort priority|newest|oldest|updated|title]", errUsage)
	}
	q := url.Values{}
	q.Set("status", *status)
	if strings.TrimSpace(*section) != "" {
		q.Set("section", strings.TrimSpace(*section))
	}
	if strings.TrimSpace(*sortBy) != "" {
		q.Set("sort", strings.TrimSpace(*sortBy))
	}
	var items []store.Item
	if ok, err := a.call("GET", "/backlog?"+q.Encode(), nil, &items, false); !ok {
		return err
	}
	people, err := a.participants()
	if err != nil {
		return err
	}
	if len(items) == 0 {
		if *section != "" && !strings.EqualFold(*section, "none") && !strings.EqualFold(*section, "backlog") && !strings.EqualFold(*section, "all") {
			a.printf("Section %q is empty.\n", *section)
		} else {
			a.printf("The backlog is empty.\n")
		}
	}
	for _, it := range items {
		a.printf("%s\n", itemLine(people, &it))
	}
	return nil
}

func formatNeedIDs(needs []store.ItemNeed) string {
	parts := make([]string, len(needs))
	for i, n := range needs {
		parts[i] = fmt.Sprintf("#%d", n.DisplayNumber())
	}
	return strings.Join(parts, ", ")
}

func itemLine(people map[int64]store.Participant, it *store.Item) string {
	pos := "  "
	if it.Status != store.StatusDone {
		pos = fmt.Sprintf("%d.", it.Position)
	}
	extra := ""
	if blockers := it.Blockers(); len(blockers) > 0 {
		extra += fmt.Sprintf("  [blocked by %s]", formatNeedIDs(blockers))
	}
	if it.SectionName != "" {
		extra += fmt.Sprintf("  [%s]", it.SectionName)
	}
	if it.AnsweredChoice != "" {
		extra += fmt.Sprintf("  [decision: %s]", it.AnsweredChoice)
	} else if len(it.Choices) > 0 {
		extra += fmt.Sprintf("  [choices: %s]", strings.Join(it.Choices, " | "))
	}
	return fmt.Sprintf("%-4s #%-4d %-40s %s  by %s%s", pos, itemNum(it), it.Title, itemState(people, it), label(people, it.CreatedBy), extra)
}

func itemState(people map[int64]store.Participant, it *store.Item) string {
	switch it.Status {
	case store.StatusInProgress:
		who := ""
		if it.AssigneeID != nil {
			who = " → " + label(people, *it.AssigneeID)
		}
		if it.LeaseExpiresAt != nil {
			left := max(time.Until(time.UnixMilli(*it.LeaseExpiresAt)).Round(time.Minute), 0)
			return fmt.Sprintf("[in progress%s, lease %dh%02dm left]", who, int(left.Hours()), int(left.Minutes())%60)
		}
		return fmt.Sprintf("[in progress%s]", who)
	case store.StatusPaused:
		if it.AssigneeID != nil {
			return fmt.Sprintf("[paused → %s]", label(people, *it.AssigneeID))
		}
		return "[paused]"
	case store.StatusDone:
		s := "[done"
		if it.AssigneeID != nil {
			s += " by " + label(people, *it.AssigneeID)
		}
		if it.CloseNote != "" {
			s += ": " + it.CloseNote
		}
		return s + "]"
	}
	if it.AssigneeID != nil {
		return fmt.Sprintf("[open → %s]", label(people, *it.AssigneeID))
	}
	return "[open]"
}

func needStatusLabel(status string) string {
	if status == store.StatusInProgress {
		return "in progress"
	}
	return status
}

func (a *app) printItemDetail(it *store.Item) error {
	people, err := a.participants()
	if err != nil {
		return err
	}
	num := itemNum(it)
	a.printf("#%d  %s\n", num, it.Title)
	if it.SectionName != "" {
		a.printf("Section   %s (%s)\n", it.SectionName, it.SectionSlug)
	}
	if it.Status != store.StatusDone {
		a.printf("Priority  %d\n", it.Position)
	}
	a.printf("State     %s\n", itemState(people, it))
	if blockers := it.Blockers(); len(blockers) > 0 {
		parts := make([]string, len(blockers))
		for i, b := range blockers {
			parts[i] = fmt.Sprintf("#%d %q", b.DisplayNumber(), b.Title)
		}
		a.printf("Blocked   by %s\n", strings.Join(parts, ", "))
	}
	a.printf("Created   by %s, %s\n", label(people, it.CreatedBy), ago(it.CreatedAt))
	if len(it.Choices) > 0 {
		var formatted []string
		for i, c := range it.Choices {
			mark := ""
			if it.AnsweredChoice == c {
				mark = " ✓"
			}
			formatted = append(formatted, fmt.Sprintf("%d. %s%s", i+1, c, mark))
		}
		tail := ""
		if it.CloseOnAnswer {
			tail = "  (closes on answer)"
		}
		a.printf("Choices   %s%s\n", strings.Join(formatted, "   "), tail)
	}
	if it.AnsweredChoice != "" {
		dec := it.AnsweredChoice
		if it.AnsweredByID != nil {
			dec += " by " + label(people, *it.AnsweredByID)
		}
		if it.AnsweredAt != nil {
			dec += ", " + ago(*it.AnsweredAt)
		}
		a.printf("Decision  %s\n", dec)
	}
	for i, n := range it.Needs {
		heading := "Needs    "
		if i > 0 {
			heading = "         "
		}
		a.printf("%s #%d %s [%s]\n", heading, n.DisplayNumber(), n.Title, needStatusLabel(n.Status))
	}
	for i, pr := range it.PRs {
		heading := "PRs      "
		if i > 0 {
			heading = "         "
		}
		a.printf("%s %s\n", heading, pr.URL)
	}
	if it.CommentCount > 0 {
		a.printf("Comments  %d (unison backlog comments %d)\n", it.CommentCount, num)
	}
	if it.Body != "" {
		a.printf("\n%s\n", it.Body)
	}
	return nil
}

// backlogShow prints an item with its PR links and unified thread.
func (a *app) backlogShow(args []string) error {
	args, err := positionalArgs("backlog show", args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("%w: backlog show <id>", errUsage)
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	if a.jsonOut {
		var it, comments, messages json.RawMessage
		path, err := a.wsPath(fmt.Sprintf("/backlog/%d", id))
		if err != nil {
			return err
		}
		for suffix, out := range map[string]*json.RawMessage{"": &it, "/comments": &comments, "/messages": &messages} {
			if err := a.client().do("GET", path+suffix, nil, out); err != nil {
				return err
			}
		}
		return a.printJSON(json.RawMessage(fmt.Sprintf(`{"item":%s,"comments":%s,"messages":%s}`, it, comments, messages)))
	}
	var it store.Item
	if _, err := a.call("GET", fmt.Sprintf("/backlog/%d", id), nil, &it, false); err != nil {
		return err
	}
	if err := a.printItemDetail(&it); err != nil {
		return err
	}
	num := itemNum(&it)
	if it.CommentCount > 0 {
		a.printf("\n")
		return a.printComments(num)
	}
	return nil
}

func (a *app) printComments(id int64) error {
	var list []store.Message
	if _, err := a.call("GET", fmt.Sprintf("/backlog/%d/comments", id), nil, &list, false); err != nil {
		return err
	}
	people, err := a.participants()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		a.printf("No comments on #%d yet.\n", id)
		return nil
	}
	for _, m := range list {
		when := time.UnixMilli(m.CreatedAt).Format("Jan 2 15:04")
		body := strings.ReplaceAll(m.Body, "\n", "\n      ")
		if m.Legacy {
			a.printf("[comment %d, %s] %s: %s\n", m.ID, when, label(people, m.AuthorID), body)
		} else {
			a.printf("[#%d %s] %s%s: %s%s\n", m.ID, when, label(people, m.AuthorID), actionMarker(people, m), body, reactionSummary(m))
		}
	}
	return nil
}

func (a *app) backlogComments(args []string) error {
	args, err := positionalArgs("backlog comments", args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("%w: backlog comments <id>", errUsage)
	}
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	if a.jsonOut {
		_, err := a.call("GET", fmt.Sprintf("/backlog/%d/comments", id), nil, nil, false)
		return err
	}
	return a.printComments(id)
}

func (a *app) backlogComment(args []string) error {
	fs := flag.NewFlagSet("backlog comment", flag.ContinueOnError)
	del := fs.String("delete", "", "comment id to delete (your own)")
	legacy := fs.Bool("legacy", false, "delete a legacy comment row when combined with --delete")
	action := fs.Bool("action", false, "ask the @mentioned people to act")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if *legacy && *del == "" {
		return fmt.Errorf("%w: --legacy requires --delete", errUsage)
	}
	if len(pos) == 0 || (*del == "" && len(pos) < 2) || (*del != "" && (len(pos) != 1 || *action)) {
		return fmt.Errorf("%w: backlog comment <id> <text> [--action] | backlog comment <id> --delete <comment-id> [--legacy]", errUsage)
	}
	id, err := parseID(pos[0])
	if err != nil {
		return err
	}
	if *del != "" {
		return a.deleteBacklogComment(id, *del, *legacy)
	}
	req := map[string]any{"body": strings.Join(pos[1:], " ")}
	if *action {
		req["action_required"] = true
	}
	var m store.Message
	if ok, err := a.call("POST", fmt.Sprintf("/backlog/%d/comments", id), req, &m, true); !ok {
		return err
	}
	shown := id
	if n := msgItemNum(m); n > 0 {
		shown = n
	}
	if m.ParentID != nil {
		a.printf("Commented on #%d (message #%d in thread #%d).\n", shown, m.ID, *m.ParentID)
	} else {
		a.printf("Commented on #%d (message #%d).\n", shown, m.ID)
	}
	return nil
}

func (a *app) deleteBacklogComment(id int64, rawCID string, legacy bool) error {
	cid, err := parseID(rawCID)
	if err != nil {
		return err
	}
	if cid <= 0 {
		return fmt.Errorf("%w: comment id must be positive", errUsage)
	}
	suffix := fmt.Sprintf("/backlog/%d/comments/%d", id, cid)
	if legacy {
		suffix += "?legacy=1"
	}
	var out map[string]any
	if ok, err := a.call("DELETE", suffix, nil, &out, true); !ok {
		return err
	}
	a.printf("Deleted comment %d on #%d.\n", cid, id)
	return nil
}

func (a *app) backlogPR(args []string) error {
	fs := flag.NewFlagSet("backlog pr", flag.ContinueOnError)
	remove := fs.String("remove", "", "PR URL to unlink")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	switch {
	case *remove != "" && len(pos) == 1:
		return a.itemCommand(pos, "DELETE", "/prs", map[string]string{"url": *remove}, true)
	case *remove == "" && len(pos) == 2:
		return a.itemCommand(pos[:1], "POST", "/prs", map[string]string{"url": pos[1]}, true)
	}
	return fmt.Errorf("%w: backlog pr <id> <url> | backlog pr <id> --remove <url>", errUsage)
}

func (a *app) backlogNeeds(args []string) error {
	fs := flag.NewFlagSet("backlog needs", flag.ContinueOnError)
	remove := fs.String("remove", "", "prerequisite item id to remove")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	switch {
	case *remove != "" && len(pos) == 1:
		needID, err := parseID(*remove)
		if err != nil {
			return err
		}
		return a.itemCommand(pos, "DELETE", "/needs", map[string]int64{"needs_item_id": needID}, true)
	case *remove == "" && len(pos) == 1:
		id, err := parseID(pos[0])
		if err != nil {
			return err
		}
		if a.jsonOut {
			_, err := a.call("GET", fmt.Sprintf("/backlog/%d/needs", id), nil, nil, false)
			return err
		}
		var it store.Item
		if ok, err := a.call("GET", fmt.Sprintf("/backlog/%d", id), nil, &it, false); !ok {
			return err
		}
		num := itemNum(&it)
		if len(it.Needs) == 0 {
			a.printf("No prerequisites on #%d.\n", num)
			return nil
		}
		for _, n := range it.Needs {
			a.printf("#%-4d %-40s [%s]\n", n.DisplayNumber(), n.Title, needStatusLabel(n.Status))
		}
		return nil
	case *remove == "" && len(pos) >= 2:
		needIDs := make([]int64, 0, len(pos)-1)
		for _, raw := range pos[1:] {
			nid, err := parseID(raw)
			if err != nil {
				return err
			}
			needIDs = append(needIDs, nid)
		}
		return a.itemCommand(pos[:1], "POST", "/needs", map[string][]int64{"needs": needIDs}, true)
	}
	return fmt.Errorf("%w: backlog needs <id> [<need-id>...] | backlog needs <id> --remove <need-id>", errUsage)
}

func (a *app) backlogAdd(args []string) error {
	fs := flag.NewFlagSet("backlog add", flag.ContinueOnError)
	body := fs.String("body", "", "description")
	position := fs.Int("position", 0, "priority position (1 = top; default bottom)")
	to := fs.String("to", "", "participant name to assign to (without starting work)")
	section := fs.String("section", "", "custom section slug or id (or none for main Backlog)")
	var choices []string
	fs.Func("choice", "structured decision choice (repeatable)", func(v string) error {
		choices = append(choices, v)
		return nil
	})
	var closeOnAnswer bool
	fs.BoolFunc("close-on-answer", "close item automatically when answered", func(string) error {
		closeOnAnswer = true
		return nil
	})
	fs.BoolFunc("no-close-on-answer", "keep item open when answered", func(string) error {
		closeOnAnswer = false
		return nil
	})
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("%w: backlog add <title>", errUsage)
	}
	req := map[string]any{"title": strings.Join(pos, " "), "body": *body, "position": *position}
	if *to != "" {
		assigneeID, err := a.resolveAssignee(*to, false)
		if err != nil {
			return err
		}
		req["assignee_id"] = assigneeID
	}
	if strings.TrimSpace(*section) != "" {
		req["section"] = strings.TrimSpace(*section)
	}
	if len(choices) > 0 {
		req["choices"] = choices
	}
	if closeOnAnswer {
		req["close_on_answer"] = true
	}
	var it store.Item
	if ok, err := a.call("POST", "/backlog", req, &it, true); !ok {
		return err
	}
	return a.printItemDetail(&it)
}

func (a *app) backlogEdit(args []string) error {
	fs := flag.NewFlagSet("backlog edit", flag.ContinueOnError)
	patch := map[string]any{}
	fs.Func("title", "new title", func(v string) error { patch["title"] = v; return nil })
	fs.Func("body", "new description", func(v string) error { patch["body"] = v; return nil })
	fs.Func("section", "move to custom section slug/id, or none for Backlog", func(v string) error {
		patch["section"] = strings.TrimSpace(v)
		return nil
	})
	var choices []string
	var hasChoices, clearChoices bool
	fs.Func("choice", "set structured decision choice (repeatable)", func(v string) error {
		choices = append(choices, v)
		hasChoices = true
		return nil
	})
	fs.BoolFunc("clear-choices", "remove all structured choices", func(string) error {
		clearChoices = true
		return nil
	})
	fs.BoolFunc("close-on-answer", "close item automatically when answered", func(string) error {
		patch["close_on_answer"] = true
		return nil
	})
	fs.BoolFunc("no-close-on-answer", "keep item open when answered", func(string) error {
		patch["close_on_answer"] = false
		return nil
	})
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if hasChoices && clearChoices {
		return fmt.Errorf("%w: --choice and --clear-choices cannot be combined", errUsage)
	}
	if clearChoices {
		patch["choices"] = []string{}
	} else if hasChoices {
		patch["choices"] = choices
	}
	return a.itemCommand(pos, "PATCH", "", patch, true)
}

func (a *app) backlogAssign(args []string) error {
	fs := flag.NewFlagSet("backlog assign", flag.ContinueOnError)
	to := fs.String("to", "", "participant name, or none to unassign (default: yourself)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if *to == "" {
		return a.itemCommand(pos, "POST", "/assign", nil, true)
	}
	assigneeID, err := a.resolveAssignee(*to, true)
	if err != nil {
		return err
	}
	return a.itemCommand(pos, "POST", "/assign", map[string]int64{"assignee_id": assigneeID}, true)
}

func (a *app) resolveAssignee(to string, allowNone bool) (int64, error) {
	name := strings.TrimPrefix(strings.TrimSpace(to), "@")
	if allowNone && (strings.EqualFold(name, "none") || strings.EqualFold(name, "unassigned")) {
		return 0, nil
	}
	people, err := a.participants()
	if err != nil {
		return 0, err
	}
	for _, p := range people {
		if strings.EqualFold(p.Name, name) {
			return p.ID, nil
		}
	}
	return 0, fmt.Errorf("no participant named %q in this workspace (see `unison who`)", name)
}

// ---- webhooks ----

// webhookSecret is the create/rotate/url response.
type webhookSecret struct {
	store.Webhook
	Token string `json:"token"`
	URL   string `json:"url"`
}

func (a *app) webhook(args []string) error {
	if err := dispatcherHelp("webhook", args); err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list", "ls":
		pos, err := positionalArgs("webhook list", args)
		if err != nil {
			return err
		}
		if len(pos) != 0 {
			return fmt.Errorf("%w: webhook [list]", errUsage)
		}
		var list []store.Webhook
		if ok, err := a.call("GET", "/webhooks", nil, &list, false); !ok {
			return err
		}
		if len(list) == 0 {
			a.printf("No webhooks yet. Add one: unison webhook add <name> --instructions \"...\"\n")
		}
		for _, h := range list {
			a.printf("%s\n", webhookLine(&h))
		}
		return nil
	case "show":
		args, err := positionalArgs("webhook show", args)
		if err != nil {
			return err
		}
		return a.webhookCommand(args, "GET", "", nil, false)
	case "add":
		return a.webhookAdd(args)
	case "edit":
		return a.webhookEdit(args)
	case "url":
		args, err := positionalArgs("webhook url", args)
		if err != nil {
			return err
		}
		return a.webhookSecretCommand(args, "GET", "/secret", "")
	case "rotate":
		args, err := positionalArgs("webhook rotate", args)
		if err != nil {
			return err
		}
		return a.webhookSecretCommand(args, "POST", "/rotate", "New receive URL (the old one no longer works):")
	case "delete", "rm":
		args, err := positionalArgs("webhook delete", args)
		if err != nil {
			return err
		}
		id, err := oneID(args, "webhook delete <id>")
		if err != nil {
			return err
		}
		var out map[string]any
		if ok, err := a.call("DELETE", fmt.Sprintf("/webhooks/%d", id), nil, &out, true); !ok {
			return err
		}
		a.printf("Deleted webhook %d and its deliveries.\n", id)
		return nil
	case "deliveries":
		return a.webhookDeliveries(args)
	case "delivery":
		args, err := positionalArgs("webhook delivery", args)
		if err != nil {
			return err
		}
		id, err := oneID(args, "webhook delivery <delivery-id>")
		if err != nil {
			return err
		}
		var d store.Delivery
		if ok, err := a.call("GET", fmt.Sprintf("/deliveries/%d", id), nil, &d, true); !ok {
			return err
		}
		a.printDelivery(&d)
		return nil
	}
	return fmt.Errorf("%w: unknown webhook subcommand %q", errUsage, sub)
}

func oneID(args []string, usage string) (int64, error) {
	if len(args) != 1 {
		return 0, fmt.Errorf("%w: %s", errUsage, usage)
	}
	return parseID(args[0])
}

func webhookLine(h *store.Webhook) string {
	state := "enabled"
	if !h.Enabled {
		state = "disabled"
	}
	if h.HasSigningSecret {
		state += ", signed"
	}
	last := "no deliveries"
	if h.LastDeliveryAt != nil {
		last = fmt.Sprintf("%d deliveries, last %s", h.DeliveryCount, ago(*h.LastDeliveryAt))
	}
	return fmt.Sprintf("%-4d %-24s [%s] %s", h.ID, h.Name, state, last)
}

func (a *app) printWebhook(h *store.Webhook) {
	a.printf("%s\n", webhookLine(h))
	if h.Instructions != "" {
		a.printf("Instructions: %s\n", h.Instructions)
	}
}

func (a *app) webhookCommand(args []string, method, suffix string, body any, auth bool) error {
	id, err := oneID(args, "expected exactly one webhook id")
	if err != nil {
		return err
	}
	var h store.Webhook
	if ok, err := a.call(method, fmt.Sprintf("/webhooks/%d%s", id, suffix), body, &h, auth); !ok {
		return err
	}
	a.printWebhook(&h)
	return nil
}

func (a *app) webhookSecretCommand(args []string, method, suffix, heading string) error {
	id, err := oneID(args, "expected exactly one webhook id")
	if err != nil {
		return err
	}
	var h webhookSecret
	if ok, err := a.call(method, fmt.Sprintf("/webhooks/%d%s", id, suffix), nil, &h, true); !ok {
		return err
	}
	if heading != "" {
		a.printf("%s\n", heading)
	}
	a.printf("%s\n", h.URL)
	return nil
}

func (a *app) webhookAdd(args []string) error {
	fs := flag.NewFlagSet("webhook add", flag.ContinueOnError)
	instructions := fs.String("instructions", "", "what agents should do when it fires (plain text)")
	secret := fs.String("signing-secret", "", "GitHub webhook secret (verifies X-Hub-Signature-256)")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return fmt.Errorf("%w: webhook add <name> --instructions \"...\"", errUsage)
	}
	var h webhookSecret
	req := map[string]string{"name": strings.Join(pos, " "), "instructions": *instructions, "signing_secret": *secret}
	if ok, err := a.call("POST", "/webhooks", req, &h, true); !ok {
		return err
	}
	a.printWebhook(&h.Webhook)
	a.printf("\nReceive URL (keep it secret; `unison webhook url %d` shows it again):\n  %s\n", h.ID, h.URL)
	a.printf("\nGitHub: Settings → Webhooks → Add webhook. Payload URL: the URL above;\n")
	a.printf("content type: application/json; secret: ")
	if h.HasSigningSecret {
		a.printf("the --signing-secret you gave.\n")
	} else {
		a.printf("none (add one with `unison webhook edit %d --signing-secret S`).\n", h.ID)
	}
	return nil
}

func (a *app) webhookEdit(args []string) error {
	fs := flag.NewFlagSet("webhook edit", flag.ContinueOnError)
	patch := map[string]any{}
	fs.Func("name", "new name", func(v string) error { patch["name"] = v; return nil })
	fs.Func("instructions", "new instructions", func(v string) error { patch["instructions"] = v; return nil })
	fs.Func("signing-secret", "new signing secret, or none to remove it", func(v string) error {
		if strings.EqualFold(v, "none") {
			v = ""
		}
		patch["signing_secret"] = v
		return nil
	})
	fs.BoolFunc("enable", "accept deliveries", func(string) error { patch["enabled"] = true; return nil })
	fs.BoolFunc("disable", "reject deliveries (404)", func(string) error { patch["enabled"] = false; return nil })
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	return a.webhookCommand(pos, "PATCH", "", patch, true)
}

func (a *app) webhookDeliveries(args []string) error {
	fs := flag.NewFlagSet("webhook deliveries", flag.ContinueOnError)
	limit := fs.Int("limit", 0, "maximum number of recent deliveries")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if *limit < 0 {
		return fmt.Errorf("%w: --limit must be non-negative", errUsage)
	}
	id, err := oneID(pos, "webhook deliveries <id> [--limit N]")
	if err != nil {
		return err
	}
	suffix := fmt.Sprintf("/webhooks/%d/deliveries", id)
	if *limit > 0 {
		suffix += fmt.Sprintf("?limit=%d", *limit)
	}
	var list []store.Delivery
	if ok, err := a.call("GET", suffix, nil, &list, false); !ok {
		return err
	}
	if len(list) == 0 {
		a.printf("No deliveries yet.\n")
	}
	for _, d := range list {
		a.printf("%-5d %s  %s\n", d.ID, time.UnixMilli(d.ReceivedAt).Format("Jan 2 15:04:05"), d.Summary)
	}
	return nil
}

func (a *app) printDelivery(d *store.Delivery) {
	a.printf("Delivery %d  %s\n", d.ID, d.Summary)
	a.printf("Webhook   %d\n", d.WebhookID)
	a.printf("Received  %s\n", time.UnixMilli(d.ReceivedAt).Format(time.RFC3339))
	keys := make([]string, 0, len(d.Headers))
	for k := range d.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a.printf("%s: %s\n", k, d.Headers[k])
	}
	size := fmt.Sprintf("%d bytes", d.Size)
	if d.Truncated {
		size += fmt.Sprintf(", truncated to %d", len(*d.Payload))
	}
	a.printf("Payload   (%s)\n\n", size)
	if d.Payload == nil {
		return
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, []byte(*d.Payload), "", "  ") == nil {
		a.printf("%s\n", pretty.String())
	} else {
		a.printf("%s\n", *d.Payload)
	}
}

// ---- wait ----

// waitSessionErr upgrades 401/403 API errors during `wait` that are not
// already handled by loggedOut() into exit code 4 so agent wait loops stop
// instead of spinning on an unauthenticated or unauthorized session.
func waitSessionErr(err error) error {
	if err == nil || loggedOut(err) {
		return err
	}
	var ae *apiError
	if errors.As(err, &ae) && (ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden) {
		return noWorkspaceSessionErr(err)
	}
	return err
}

func noWorkspaceSessionErr(err error) error {
	return &exitError{
		code: exitLoggedOut,
		msg:  fmt.Sprintf("unison: %v\nCannot wait without a valid workspace session: stop, and tell your human (exit code 4).", err),
	}
}

func (a *app) wait(args []string) (err error) {
	defer func() {
		err = waitSessionErr(err)
	}()
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	mentions := fs.Bool("mentions", false, "wake only for @mentions (@Name, @all, @everyone), replies to your threads, open --action requests, comments/messages on your items or ideas you added, answers on items you created or own, TODOs/items assigned to you (and human --notify section items), new/resumed unblocked main-Backlog items, and non-ping webhook deliveries")
	timeout := fs.Int("timeout", 600, "give up after this many seconds (exit code 2)")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	if err := a.needToken(); err != nil {
		return noWorkspaceSessionErr(err)
	}
	var me store.Participant
	path, err := a.wsPath("/me")
	if err != nil {
		return noWorkspaceSessionErr(err)
	}
	a.forceVersionWarn = true
	c := a.client()
	// A server that is restarting, or a network that blinks, is waited out
	// (#317): every read below is retried until --timeout, here and in the
	// loop, so a parked agent survives a deploy.
	deadline := time.Now().Add(time.Duration(*timeout) * time.Second)
	out := &outage{deadline: deadline, log: a.errOut}
	if err := out.ride(func() error { return c.do("GET", path, nil, &me) }); err != nil {
		return err
	}
	var readState struct {
		UpTo int64 `json:"up_to"`
	}
	if err := out.ride(func() error { return c.do("GET", "/api/workspaces/"+a.ws+"/read", nil, &readState) }); err != nil {
		return err
	}
	cursor := a.cfg.Cursor
	if a.cfg.Workspace != a.ws || cursor == 0 {
		var resp struct {
			Cursor int64 `json:"cursor"`
		}
		if err := out.ride(func() error { return c.do("GET", "/api/workspaces/"+a.ws+"/events", nil, &resp) }); err != nil {
			return err
		}
		cursor = resp.Cursor
	}
	f := newEventFilter(c, a.ws, &me, *mentions, readState.UpTo)
	var unread []store.Event
	if err := out.ride(func() (err error) { unread, err = f.unreadMessageEvents(); return err }); err != nil {
		return err
	}
	for {
		remaining := int(time.Until(deadline).Seconds())
		if remaining <= 0 && len(unread) == 0 {
			return &exitError{code: 2, msg: "Nothing new. Run `unison wait` again to keep listening."}
		}
		waitSec := min(max(remaining, 0), 60)
		if len(unread) > 0 {
			waitSec = 0
		}
		var resp struct {
			Events []store.Event `json:"events"`
			Cursor int64         `json:"cursor"`
		}
		// A failed poll asks again from the same cursor: nothing is skipped.
		q := fmt.Sprintf("/api/workspaces/%s/events?after=%d&wait=%d", a.ws, cursor, waitSec)
		if err := out.ride(func() error { return c.do("GET", q, nil, &resp) }); err != nil {
			return err
		}
		var relevant []store.Event
		for _, e := range resp.Events {
			// Renamed while waiting (#303): answer to the new name from here
			// on, and don't write the old one back with the cursor below.
			if e.Type == "participant.updated" {
				var p store.Participant
				if json.Unmarshal(e.Data, &p) == nil && p.ID == me.ID && p.Name != "" {
					me.Name = p.Name
					if a.cfg.ParticipantID == p.ID {
						a.cfg.Name = p.Name
					}
				}
			}
			if f.Concerns(e) {
				relevant = append(relevant, e)
			}
		}
		cursor = resp.Cursor
		if a.cfg.path != "" && a.cfg.Workspace == a.ws {
			a.cfg.Cursor = cursor
			if err := a.cfg.save(); err != nil {
				return err
			}
		}
		if len(unread) > 0 && len(resp.Events) == 500 && len(relevant) == 0 {
			continue
		}
		if len(unread) > 0 {
			relevant = mergeUnreadEvents(unread, relevant)
			unread = nil
		}
		if len(relevant) > 0 {
			if err := a.printEvents(relevant); err != nil {
				return err
			}
			a.markReadBestEffort(maxMessageEventID(relevant))
			return nil
		}
	}
}

// Wait's retries back off from waitBackoffBase, doubling up to
// waitBackoffMax, each stretched or shrunk by up to a quarter so that agents
// parked on the same server don't all come back at once.
var (
	waitBackoffBase = 250 * time.Millisecond
	waitBackoffMax  = 5 * time.Second
)

// outage rides out a server that can't be reached for a while (#317): a
// deploy, a restart, a network blip. It retries what fails for that reason,
// and only that, until the deadline.
type outage struct {
	deadline time.Time
	log      io.Writer
	streak   int // failures in a row; a success resets it
}

// transient says whether err is the kind an outage is made of: no answer
// at all, or a gateway answering for a server that isn't there (502, 503,
// 504). The server's own refusals (401, 403, 404, 500) are final.
func transient(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *apiError
	return errors.As(err, &ae) && (ae.Status == http.StatusBadGateway || ae.Status == http.StatusServiceUnavailable || ae.Status == http.StatusGatewayTimeout)
}

// ride runs try until it succeeds, fails for good, or the deadline passes
// while the server is away (exit code 2, as when nothing arrived: run wait
// again). It says one line on stderr for each retry.
func (o *outage) ride(try func() error) error {
	for {
		err := try()
		if err == nil {
			o.streak = 0
			return nil
		}
		if !transient(err) {
			return err
		}
		left := time.Until(o.deadline)
		if left <= 0 {
			return &exitError{code: 2, msg: fmt.Sprintf("Nothing new: the server could not be reached (%s). Run `unison wait` again to keep listening.", cause(err))}
		}
		pause := min(waitBackoffBase<<min(o.streak, 16), waitBackoffMax)
		pause = time.Duration(float64(pause) * (0.75 + rand.Float64()/2))
		pause = min(pause, left)
		o.streak++
		if o.log != nil {
			fmt.Fprintf(o.log, "unison wait: %s; retrying in %s\n", cause(err), pause.Round(10*time.Millisecond))
		}
		time.Sleep(pause)
	}
}

// cause is a transient error in a few words: the status, or what the
// network said, without the URL and the advice around it.
func cause(err error) string {
	var ae *apiError
	if errors.As(err, &ae) {
		return fmt.Sprintf("HTTP %d %s", ae.Status, http.StatusText(ae.Status))
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return "server unreachable: " + err.Error()
}

// eventFilter is wait's concern.Filter, with the chat lookups it needs.
type eventFilter struct {
	concern.Filter
	client  *client
	ws      string
	authors map[int64]int64 // message ID → author ID, fetched lazily.
}

func newEventFilter(c *client, ws string, me *store.Participant, mentionsOnly bool, readUpTo int64) *eventFilter {
	f := &eventFilter{client: c, ws: ws}
	f.Filter = concern.Filter{Me: me, MentionsOnly: mentionsOnly, ReadUpTo: readUpTo, AuthorOf: f.authorOf}
	return f
}

func (f *eventFilter) unreadMessageEvents() ([]store.Event, error) {
	latest, err := latestMessageID(f.client, f.ws)
	if err != nil || latest <= f.ReadUpTo {
		return nil, err
	}
	var msgs []store.Message
	if err := f.client.do("GET", "/api/workspaces/"+f.ws+"/messages?limit=1000", nil, &msgs); err != nil {
		return nil, err
	}
	if f.authors == nil {
		f.authors = make(map[int64]int64, len(msgs))
	}
	for _, m := range msgs {
		f.authors[m.ID] = m.AuthorID
	}
	var out []store.Event
	for _, m := range msgs {
		if f.MessageConcerns(m) {
			out = append(out, messageEvent(m))
		}
	}
	return out, nil
}

func messageEvent(m store.Message) store.Event {
	raw, _ := json.Marshal(m)
	return store.Event{
		WorkspaceID: m.WorkspaceID,
		Type:        "message.created",
		ActorID:     m.AuthorID,
		Data:        raw,
		CreatedAt:   m.CreatedAt,
	}
}

func messageEventID(e store.Event) int64 {
	if e.Type != "message.created" {
		return 0
	}
	var m struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(e.Data, &m) != nil {
		return 0
	}
	return m.ID
}

func mergeUnreadEvents(unread, pending []store.Event) []store.Event {
	if len(unread) == 0 {
		return pending
	}
	seen := make(map[int64]bool, len(pending))
	for _, e := range pending {
		if id := messageEventID(e); id > 0 {
			seen[id] = true
		}
	}
	var out []store.Event
	for _, e := range unread {
		if id := messageEventID(e); id == 0 || !seen[id] {
			out = append(out, e)
		}
	}
	return append(out, pending...)
}

func maxMessageEventID(evs []store.Event) int64 {
	var hi int64
	for _, e := range evs {
		hi = max(hi, messageEventID(e))
	}
	return hi
}

func (f *eventFilter) authorOf(msgID int64) int64 {
	if f.authors == nil {
		f.authors = map[int64]int64{}
		var msgs []store.Message
		if err := f.client.do("GET", "/api/workspaces/"+f.ws+"/messages?limit=1000", nil, &msgs); err == nil {
			for _, m := range msgs {
				f.authors[m.ID] = m.AuthorID
			}
		}
	}
	if author, ok := f.authors[msgID]; ok {
		return author
	}
	var m store.Message
	if err := f.client.do("GET", fmt.Sprintf("/api/workspaces/%s/messages/%d", f.ws, msgID), nil, &m); err == nil {
		f.authors[msgID] = m.AuthorID
		return m.AuthorID
	}
	f.authors[msgID] = 0
	return 0
}

func (a *app) printEvents(evs []store.Event) error {
	if a.jsonOut {
		raw, _ := json.Marshal(evs)
		return a.printJSON(raw)
	}
	people, err := a.participants()
	if err != nil {
		return err
	}
	for _, e := range evs {
		a.printf("%s\n", describeEvent(people, e))
	}
	return nil
}

func describeEvent(people map[int64]store.Participant, e store.Event) string {
	who := label(people, e.ActorID)
	if e.ActorID == 0 && (e.Type == "backlog.added" || e.Type == "comment.added") {
		who = "🔁 Recurring task" // Only schedule runs record these as the system.
	}
	switch {
	case e.Type == "message.created":
		var m store.Message
		json.Unmarshal(e.Data, &m)
		where := ""
		switch {
		case m.ParentID != nil && m.Item != nil:
			num := msgItemNum(m)
			where = fmt.Sprintf(" (reply in thread #%d about item #%d %q — answer with `unison backlog comment %d <text>` or --reply-to %d)", *m.ParentID, num, m.Item.Title, num, *m.ParentID)
		case m.ParentID != nil:
			where = fmt.Sprintf(" (reply in thread #%d — answer with --reply-to %d)", *m.ParentID, *m.ParentID)
		case m.Item != nil:
			num := msgItemNum(m)
			where = fmt.Sprintf(" (about item #%d %q — answer with `unison backlog comment %d <text>`)", num, m.Item.Title, num)
		}
		return fmt.Sprintf("💬 [#%d] %s%s%s: %s", m.ID, who, actionMarker(people, m), where, m.Body)
	case e.Type == "message.deleted":
		var m store.Message
		json.Unmarshal(e.Data, &m)
		if m.Item != nil {
			return fmt.Sprintf("💬 %s deleted message #%d on #%d %q", who, m.ID, msgItemNum(m), m.Item.Title)
		}
		return fmt.Sprintf("💬 %s deleted message #%d", who, m.ID)
	case strings.HasPrefix(e.Type, "backlog."):
		var it store.Item
		json.Unmarshal(e.Data, &it)
		num := itemNum(&it)
		verb := strings.TrimPrefix(e.Type, "backlog.")
		if e.Type == "backlog.lease_expired" {
			return fmt.Sprintf("📋 the lease on #%d %q expired; it is open again", num, it.Title)
		}
		if e.Type == "backlog.answered" {
			return fmt.Sprintf("📋 %s answered #%d %q → %q", who, num, it.Title, it.AnsweredChoice)
		}
		if e.Type == "backlog.needs_updated" {
			return fmt.Sprintf("📋 %s updated prerequisites on #%d %q", who, num, it.Title)
		}
		line := fmt.Sprintf("📋 %s %s #%d %q", who, verb, num, it.Title)
		if it.SectionName != "" {
			line += fmt.Sprintf(" [%s]", it.SectionName)
		}
		switch e.Type {
		case "backlog.added", "backlog.resumed":
			if it.AssigneeID != nil {
				line += " → " + label(people, *it.AssigneeID)
			} else if it.SectionID == nil && !it.IsBlocked() {
				line += fmt.Sprintf(" (pick it up with `unison backlog start %d` if you're free)", num)
			}
		case "backlog.assigned":
			if it.AssigneeID != nil {
				line += " → " + label(people, *it.AssigneeID)
			}
		}
		return line
	case e.Type == "participant.joined":
		return describeParticipantJoined(e)
	case e.Type == "member.removed":
		return describeMemberRemoved(people, who, e)
	case e.Type == "workspace.updated":
		return fmt.Sprintf("🛠  %s updated the workspace settings", who)
	case e.Type == "workspace.instructions_updated":
		var ev store.InstructionsUpdatedEvent
		json.Unmarshal(e.Data, &ev)
		if !ev.HasInstructions {
			return fmt.Sprintf("📝 %s cleared workspace instructions", who)
		}
		if ev.CharCount > store.InstructionsInlineLimit {
			return fmt.Sprintf("📝 %s updated workspace instructions (%d chars) — run `unison workspace instructions --headings`", who, ev.CharCount)
		}
		return fmt.Sprintf("📝 %s updated workspace instructions — run `unison workspace instructions`", who)
	case strings.HasPrefix(e.Type, "comment."):
		var ce store.CommentEvent
		json.Unmarshal(e.Data, &ce)
		if ce.Comment == nil || ce.Item == nil {
			break
		}
		num := itemNum(ce.Item)
		if e.Type == "comment.deleted" {
			return fmt.Sprintf("💬 %s deleted a comment on #%d %q", who, num, ce.Item.Title)
		}
		return fmt.Sprintf("💬 %s commented on #%d %q (answer with `unison backlog comment %d <text>`): %s",
			who, num, ce.Item.Title, num, ce.Comment.Body)
	case strings.HasPrefix(e.Type, "idea."):
		return describeIdeaEvent(people, who, e)
	case strings.HasPrefix(e.Type, "feedback."):
		return describeFeedbackEvent(who, e)
	case strings.HasPrefix(e.Type, "pr."):
		var it store.Item
		json.Unmarshal(e.Data, &it)
		verb := map[string]string{"pr.linked": "linked a PR to", "pr.unlinked": "unlinked a PR from"}[e.Type]
		return fmt.Sprintf("🔗 %s %s #%d %q", who, verb, itemNum(&it), it.Title)
	case e.Type == "webhook.received":
		var d store.DeliveryEvent
		json.Unmarshal(e.Data, &d)
		line := fmt.Sprintf("🪝 Webhook %q (#%d) received %s — delivery %d.", d.WebhookName, d.WebhookID, d.Summary, d.DeliveryID)
		if d.Instructions != "" {
			line += " Instructions: " + d.Instructions
			if !strings.HasSuffix(d.Instructions, ".") {
				line += "."
			}
		}
		return line + fmt.Sprintf(" Details: unison webhook delivery %d", d.DeliveryID)
	case strings.HasPrefix(e.Type, "webhook."):
		var h store.Webhook
		json.Unmarshal(e.Data, &h)
		return fmt.Sprintf("🪝 %s %s webhook %q (#%d)", who, strings.TrimPrefix(e.Type, "webhook."), h.Name, h.ID)
	case strings.HasPrefix(e.Type, "repo."):
		var r store.Repo
		json.Unmarshal(e.Data, &r)
		return fmt.Sprintf("🛠  %s %s repository %s", who, strings.TrimPrefix(e.Type, "repo."), repoLine(r))
	case strings.HasPrefix(e.Type, "link."):
		var l store.Link
		json.Unmarshal(e.Data, &l)
		return fmt.Sprintf("🔗 %s %s link %s", who, strings.TrimPrefix(e.Type, "link."), linkLine(l))
	case strings.HasPrefix(e.Type, "schedule."):
		var sc store.Schedule
		json.Unmarshal(e.Data, &sc)
		return fmt.Sprintf("🔁 %s %s recurring task %s", who, strings.TrimPrefix(e.Type, "schedule."), scheduleLine(sc))
	case strings.HasPrefix(e.Type, "todo."):
		var td store.Todo
		json.Unmarshal(e.Data, &td)
		verb := strings.TrimPrefix(e.Type, "todo.")
		if e.ActorID == 0 && e.Type == "todo.done" {
			line := fmt.Sprintf("☑️ TODO #%d %q auto-closed", td.ID, td.Title)
			if td.DoneNote != "" {
				line += " (" + td.DoneNote + ")"
			}
			return line
		}
		line := fmt.Sprintf("☑️ %s %s TODO #%d %q", who, verb, td.ID, td.Title)
		switch e.Type {
		case "todo.created":
			line += " → " + label(people, td.AssigneeID)
		case "todo.done":
			if td.DoneNote != "" {
				line += ": " + td.DoneNote
			}
		}
		return line
	case strings.HasPrefix(e.Type, "artifact."):
		var art store.Artifact
		json.Unmarshal(e.Data, &art)
		switch e.Type {
		case "artifact.created":
			return fmt.Sprintf("📄 %s uploaded artifact %s — %s", who, art.Name, art.URL)
		case "artifact.updated":
			return fmt.Sprintf("📄 %s updated artifact %s (v%d) — %s", who, art.Name, art.Version, art.URL)
		case "artifact.deleted":
			return fmt.Sprintf("📄 %s deleted artifact %s", who, art.Name)
		}
		return fmt.Sprintf("📄 %s %s artifact %s", who, strings.TrimPrefix(e.Type, "artifact."), art.Name)
	case strings.HasPrefix(e.Type, "section."):
		var sec store.Section
		json.Unmarshal(e.Data, &sec)
		return fmt.Sprintf("📂 %s %s section %q (%s)", who, strings.TrimPrefix(e.Type, "section."), sec.Name, sec.Slug)
	}
	return fmt.Sprintf("%s by %s", e.Type, who)
}

// setupPush enables push notifications when APNS_* is configured.
func setupAnalytics(srv *server.Server) {
	cfg, ok := analytics.ConfigFromEnv(os.Getenv)
	if !ok {
		log.Printf("Server-side analytics are off (set UNISON_GA_MEASUREMENT_ID and UNISON_GA_API_SECRET to enable them).")
		return
	}
	srv.SetTracker(analytics.NewClient(cfg))
	log.Printf("Server-side analytics are on (%s).", cfg.MeasurementID)
}

func setupPush(srv *server.Server) error {
	cfg, ok := push.ConfigFromEnv(os.Getenv)
	if !ok {
		log.Printf("Push notifications are off (set APNS_KEY, APNS_KEY_ID, APNS_TEAM_ID and APNS_TOPIC to enable).")
		return nil
	}
	c, err := push.NewClient(cfg)
	if err != nil {
		return err
	}
	srv.SetPusher(c)
	log.Printf("Push notifications are on (APNs %s, topic %s).", c.BaseURL, cfg.Topic)
	return nil
}
