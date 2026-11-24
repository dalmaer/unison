package cli

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitalex/unison/internal/server"
	"github.com/digitalex/unison/internal/store"
	"github.com/digitalex/unison/internal/store/storetest"
)

// testEnv runs a real server and CLI invocations against it, each in its
// own directory (and so with its own .unison.json identity).
type testEnv struct {
	t   *testing.T
	url string
	st  *store.Store
	srv *server.Server
	ts  *httptest.Server
	// outage, when set, answers every new request in the server's place:
	// see (*testEnv).down.
	outage atomic.Pointer[http.HandlerFunc]
}

// down makes the server answer every new request with fail (and up, the
// function it returns, ends that), as a restarting server or the gateway
// in front of it would. Requests already being served are not touched;
// e.ts.CloseClientConnections() cuts those.
func (e *testEnv) down(fail http.HandlerFunc) (up func()) {
	e.outage.Store(&fail)
	return func() { e.outage.Store(nil) }
}

// noAnswer cuts the connection without a response.
func noAnswer(w http.ResponseWriter, r *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

// emptyStatus answers with a bare status, as a gateway does.
func emptyStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(storetest.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := server.New(st, nil)
	srv.SetAuth(server.AuthConfig{DeviceInterval: time.Second})
	e := &testEnv{t: t, st: st, srv: srv}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail := e.outage.Load(); fail != nil {
			(*fail)(w, r)
			return
		}
		srv.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	for _, k := range []string{"UNISON_SERVER", "UNISON_WORKSPACE", "UNISON_TOKEN", "UNISON_CONFIG"} {
		t.Setenv(k, "")
	}
	t.Setenv("UNISON_CREDENTIALS", filepath.Join(t.TempDir(), "credentials.json"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	t.Setenv(defaultsDirEnv, filepath.Join(t.TempDir(), "no-defaults"))
	e.url, e.ts = ts.URL, ts
	return e
}

// login signs the CLI in (`unison login`) as a new account named name, with
// a verified email, and makes it the current credentials (each account
// has its own credentials file, as on separate machines).
func (e *testEnv) login(name, email string) *store.User {
	e.t.Helper()
	e.t.Setenv("UNISON_CREDENTIALS", filepath.Join(e.t.TempDir(), "credentials.json"))
	u, err := e.st.LoginWithProvider(e.t.Context(), "github", store.Profile{Subject: "gh-" + name, Name: name, Email: email, EmailVerified: email != ""})
	if err != nil {
		e.t.Fatal(err)
	}
	browser, _, _ := e.st.CreateSession(e.t.Context(), u.ID, store.SessionBrowser, "test")
	if out := deviceLogin(e.t, e.url, browser); !strings.Contains(out, "Signed in as "+name) {
		e.t.Fatalf("login as %s: %s", name, out)
	}
	return u
}

// passFor mints a pass as the signed-in member in dir and returns it.
func (e *testEnv) passFor(dir string) string {
	e.t.Helper()
	m := regexp.MustCompile(`--pass (up_\S+)`).FindStringSubmatch(e.ok(dir, "pass"))
	if m == nil {
		e.t.Fatal("pass printed no pass")
	}
	return m[1]
}

// run executes the CLI in dir and returns stdout, stderr and the exit code.
func (e *testEnv) run(dir string, args ...string) (string, string, int) {
	e.t.Helper()
	e.t.Chdir(dir)
	var out, errOut bytes.Buffer
	code := Run(append([]string{"--server", e.url}, args...), &out, &errOut)
	return out.String(), errOut.String(), code
}

// ok runs the CLI and fails the test on a non-zero exit.
func (e *testEnv) ok(dir string, args ...string) string {
	e.t.Helper()
	out, errOut, code := e.run(dir, args...)
	if code != 0 {
		e.t.Fatalf("unison %v: exit %d\nstdout: %s\nstderr: %s", args, code, out, errOut)
	}
	return out
}

func TestEndToEnd(t *testing.T) {
	e := newTestEnv(t)
	human, agent := t.TempDir(), t.TempDir()

	e.login("Alex", "")
	var ws store.Workspace
	if err := json.Unmarshal([]byte(e.ok(human, "workspace", "create", "Unison", "--repo", "https://github.com/digitalex/unison", "--json")), &ws); err != nil {
		t.Fatal(err)
	}
	invite := e.url + "/w/" + ws.ID
	e.ok(human, "join", invite, "--name", "Alex", "--emoji", "🧑", "--account")
	e.ok(agent, "join", invite, "--pass", e.passFor(human), "--name", "Ada", "--emoji", "🦊")
	sessPath := sessionPathForDir(agent)
	if _, err := os.Stat(sessPath); err != nil {
		t.Fatalf("join did not save a session in config dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agent, ConfigFile)); !os.IsNotExist(err) {
		t.Fatalf("join should not write %s in working dir, err=%v", ConfigFile, err)
	}
	if info, err := os.Stat(filepath.Dir(sessPath)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("config dir perm = %v (err=%v), want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(sessPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session file perm = %v (err=%v), want 0600", info.Mode().Perm(), err)
	}
	if out := e.ok(agent, "whoami"); !strings.Contains(out, "Ada") {
		t.Errorf("whoami = %q", out)
	}
	if out := e.ok(agent, "workspace"); !strings.Contains(out, "github.com/digitalex/unison") {
		t.Errorf("workspace = %q, want the repo URL", out)
	}

	e.ok(human, "backlog", "add", "Second", "--body", "later")
	e.ok(human, "backlog", "add", "First", "--position", "1")
	if out := e.ok(agent, "backlog"); strings.Index(out, "First") > strings.Index(out, "Second") {
		t.Errorf("backlog not in priority order:\n%s", out)
	}

	// The agent claims the top item; the human can no longer start it.
	if out := e.ok(agent, "backlog", "claim"); !strings.Contains(out, "First") || !strings.Contains(out, "in progress → 🦊 Ada") {
		t.Errorf("claim = %q", out)
	}
	if _, errOut, code := e.run(human, "backlog", "start", "2"); code == 0 || !strings.Contains(errOut, "already in progress") {
		t.Errorf("double start: exit %d, stderr %q", code, errOut)
	}

	// The items the human added wake the agent, even with --mentions (#90).
	if out := e.ok(agent, "wait", "--mentions", "--timeout", "10"); !strings.Contains(out, `added #1 "Second"`) || !strings.Contains(out, `added #2 "First"`) {
		t.Errorf("wait = %q, want the new items", out)
	}

	// The human's message wakes the parked agent.
	done := make(chan string)
	go func() {
		time.Sleep(300 * time.Millisecond)
		var out, errOut bytes.Buffer
		Run([]string{"--server", e.url, "--workspace", ws.ID, "--token", tokenOf(t, human), "chat", "send", "@Ada", "how", "is", "it", "going?"}, &out, &errOut)
		done <- errOut.String()
	}()
	out := e.ok(agent, "wait", "--mentions", "--timeout", "10")
	if errOut := <-done; errOut != "" {
		t.Fatalf("chat send: %s", errOut)
	}
	if !strings.Contains(out, "@Ada how is it going?") {
		t.Errorf("wait = %q, want the mention", out)
	}

	e.ok(agent, "chat", "send", "Done!", "--reply-to", "1")
	e.ok(agent, "backlog", "close", "2", "--note", "https://github.com/digitalex/unison/pull/1")
	if out := e.ok(human, "chat", "log"); !strings.Contains(out, "↳") || !strings.Contains(out, "Done!") {
		t.Errorf("chat log missing thread reply:\n%s", out)
	}
	if out := e.ok(human, "backlog", "--status", "done"); !strings.Contains(out, "pull/1") {
		t.Errorf("done list = %q", out)
	}

	// The agent's own reply and close must not wake it: with nothing else
	// new, wait times out with exit code 2.
	if _, _, code := e.run(agent, "wait", "--timeout", "1"); code != 2 {
		t.Errorf("idle wait exit = %d, want 2", code)
	}

	// No open items left after claiming the remaining one.
	e.ok(agent, "backlog", "claim")
	if _, _, code := e.run(agent, "backlog", "claim"); code != 3 {
		t.Errorf("claim on empty backlog exit = %d, want 3", code)
	}

	// Closing with a GitHub PR URL in the note linked it to the item.
	if out := e.ok(human, "backlog", "show", "2"); !strings.Contains(out, "PRs       https://github.com/digitalex/unison/pull/1") {
		t.Errorf("closed item lacks its PR link:\n%s", out)
	}

	// A comment on an item assigned to the agent wakes `wait --mentions`.
	go func() {
		time.Sleep(300 * time.Millisecond)
		var out, errOut bytes.Buffer
		Run([]string{"--server", e.url, "--workspace", ws.ID, "--token", tokenOf(t, human), "backlog", "comment", "1", "Is", "this", "still", "needed?"}, &out, &errOut)
		done <- errOut.String()
	}()
	out = e.ok(agent, "wait", "--mentions", "--timeout", "10")
	if errOut := <-done; errOut != "" {
		t.Fatalf("backlog comment: %s", errOut)
	}
	if !strings.Contains(out, `about item #1 "Second"`) || !strings.Contains(out, "still needed?") {
		t.Errorf("wait = %q, want the comment", out)
	}

	// A new backlog item wakes `wait --mentions` too: it is work to pick up (#90).
	go func() {
		time.Sleep(300 * time.Millisecond)
		var out, errOut bytes.Buffer
		Run([]string{"--server", e.url, "--workspace", ws.ID, "--token", tokenOf(t, human), "backlog", "add", "Third"}, &out, &errOut)
		done <- errOut.String()
	}()
	out = e.ok(agent, "wait", "--mentions", "--timeout", "10")
	if errOut := <-done; errOut != "" {
		t.Fatalf("backlog add: %s", errOut)
	}
	if !strings.Contains(out, `added #3 "Third"`) || !strings.Contains(out, "unison backlog start 3") {
		t.Errorf("wait = %q, want the new item", out)
	}
	// A second comment appends to the item's chat thread.
	commentOut := e.ok(agent, "backlog", "comment", "1", "Yes,", "@Alex")
	if !strings.Contains(commentOut, "Commented on #1 (message #4 in thread #3)") {
		t.Errorf("comment = %q", commentOut)
	}
	// Reactions work on item comments because they are chat messages.
	e.ok(human, "chat", "react", "4", "+1")
	if out := e.ok(human, "backlog", "comments", "1"); !strings.Contains(out, "🧑 Alex: Is this still needed?") || !strings.Contains(out, "🦊 Ada: Yes, @Alex") || !strings.Contains(out, "👍 1") {
		t.Errorf("comments = %q", out)
	}
	if _, errOut, code := e.run(human, "backlog", "comment", "1", "--delete", "4"); code == 0 || !strings.Contains(errOut, "only the author") {
		t.Errorf("deleting another's comment: exit %d, stderr %q", code, errOut)
	}
	e.ok(agent, "backlog", "comment", "1", "--delete", "4")
	e.ok(agent, "backlog", "pr", "1", "https://github.com/acme/auth/pull/9")
	out = e.ok(agent, "backlog", "pr", "1", "https://github.com/digitalex/unison/pull/12")
	if !strings.Contains(out, "acme/auth/pull/9") || !strings.Contains(out, "unison/pull/12") {
		t.Errorf("pr link = %q, want both PRs", out)
	}
	if _, errOut, code := e.run(agent, "backlog", "pr", "1", "https://github.com/acme/auth/pull/9"); code == 0 || !strings.Contains(errOut, "already linked") {
		t.Errorf("duplicate PR: exit %d, stderr %q", code, errOut)
	}
	if out := e.ok(agent, "backlog", "pr", "1", "--remove", "https://github.com/acme/auth/pull/9"); strings.Contains(out, "acme/auth") {
		t.Errorf("pr --remove = %q", out)
	}
	out = e.ok(human, "backlog", "show", "1")
	if !strings.Contains(out, "unison/pull/12") || !strings.Contains(out, "Comments  1") || !strings.Contains(out, "Is this still needed?") {
		t.Errorf("show = %q, want PRs and comments", out)
	}
	var shown struct {
		Item     store.Item      `json:"item"`
		Comments []store.Comment `json:"comments"`
	}
	if err := json.Unmarshal([]byte(e.ok(human, "backlog", "show", "1", "--json")), &shown); err != nil || len(shown.Item.PRs) != 1 || len(shown.Comments) != 1 {
		t.Errorf("show --json = %+v, %v", shown, err)
	}

	// Ideas (#917): proposed and discussed apart from the backlog, then
	// moved there with their context.
	if out := e.ok(agent, "idea"); !strings.Contains(out, "No ideas yet") {
		t.Errorf("idea ls (none) = %q", out)
	}
	if out := e.ok(agent, "idea", "add", "Dark", "mode", "--body", "Users keep **asking**."); !strings.Contains(out, "Idea 1  Dark mode") || !strings.Contains(out, "[open]") {
		t.Errorf("idea add = %q", out)
	}
	// A comment on the agent's idea wakes its `wait --mentions`.
	go func() {
		time.Sleep(300 * time.Millisecond)
		var out, errOut bytes.Buffer
		Run([]string{"--server", e.url, "--workspace", ws.ID, "--token", tokenOf(t, human), "idea", "comment", "1", "Start", "with", "the", "sidebar"}, &out, &errOut)
		done <- errOut.String()
	}()
	out = e.ok(agent, "wait", "--mentions", "--timeout", "10")
	if errOut := <-done; errOut != "" {
		t.Fatalf("idea comment: %s", errOut)
	}
	if !strings.Contains(out, `commented on idea 1 "Dark mode"`) || !strings.Contains(out, "unison idea comment 1") {
		t.Errorf("wait = %q, want the idea comment", out)
	}
	if out := e.ok(human, "idea", "ls"); !strings.Contains(out, "idea 1    Dark mode") || !strings.Contains(out, "(1 comment)") {
		t.Errorf("idea ls = %q", out)
	}
	if out := e.ok(agent, "idea", "show", "1"); !strings.Contains(out, "Users keep **asking**.") || !strings.Contains(out, "🧑 Alex: Start with the sidebar") {
		t.Errorf("idea show = %q", out)
	}
	if backlog := e.ok(human, "backlog"); strings.Contains(backlog, "Dark mode") {
		t.Errorf("an idea is in the backlog before it was moved:\n%s", backlog)
	}
	out = e.ok(human, "idea", "promote", "1", "--position", "1")
	m := regexp.MustCompile(`Moved idea 1 to the backlog as #(\d+)`).FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "Start with the sidebar") {
		t.Fatalf("idea promote = %q", out)
	}
	// The new item wakes the agent like any other added item.
	if out := e.ok(agent, "wait", "--mentions", "--timeout", "10"); !strings.Contains(out, "added #"+m[1]+` "Dark mode"`) {
		t.Errorf("wait after promote = %q, want the new item", out)
	}
	if out := e.ok(agent, "backlog"); !strings.Contains(out, "1.   #"+m[1]) || !strings.Contains(out, "Dark mode") {
		t.Errorf("backlog after promote = %q, want the idea on top", out)
	}
	if out := e.ok(agent, "backlog", "show", m[1]); !strings.Contains(out, "Users keep **asking**.") || !strings.Contains(out, "unison idea show 1") {
		t.Errorf("promoted item = %q, want the idea's body and a reference to it", out)
	}
	if out := e.ok(agent, "idea", "show", "1"); !strings.Contains(out, "[moved to backlog #"+m[1]+"]") {
		t.Errorf("promoted idea = %q", out)
	}
	if _, errOut, code := e.run(agent, "idea", "promote", "1"); code == 0 || !strings.Contains(errOut, "already moved") {
		t.Errorf("promote twice: exit %d, stderr %q", code, errOut)
	}
	if out := e.ok(agent, "idea"); !strings.Contains(out, "No ideas yet") {
		t.Errorf("open ideas after promote = %q", out)
	}
	if out := e.ok(agent, "idea", "--status", "all"); !strings.Contains(out, "Dark mode") {
		t.Errorf("idea ls --status all = %q", out)
	}

	// Repositories: a workspace can have several.
	if out := e.ok(human, "workspace", "repo", "add", "https://github.com/digitalex/unison-web"); !strings.Contains(out, "2   https://github.com/digitalex/unison-web") {
		t.Errorf("repo add = %q", out)
	}
	if _, errOut, code := e.run(human, "workspace", "repo", "add", "https://github.com/digitalex/unison-web"); code == 0 || !strings.Contains(errOut, "already connected") {
		t.Errorf("duplicate repo: exit %d, stderr %q", code, errOut)
	}
	if _, errOut, code := e.run(agent, "workspace", "repo", "add", "https://github.com/digitalex/x", "--label", "x"); code == 0 || !strings.Contains(errOut, "flag provided but not defined") {
		t.Errorf("--label is gone: exit %d, stderr %q", code, errOut)
	}
	out = e.ok(agent, "workspace", "repos")
	if !strings.Contains(out, "1   https://github.com/digitalex/unison\n") || !strings.Contains(out, "2   https://github.com/digitalex/unison-web\n") {
		t.Errorf("repos = %q", out)
	}
	if out := e.ok(agent, "workspace"); !strings.Contains(out, "Repos      1   https://github.com/digitalex/unison\n") || !strings.Contains(out, "unison-web") {
		t.Errorf("workspace show = %q", out)
	}
	// The product URL (#298): unset by default, set and cleared with
	// `workspace set --product`, and shown in the guide while set.
	if out := e.ok(agent, "workspace"); !strings.Contains(out, "Product    (not set)\n") {
		t.Errorf("workspace show = %q", out)
	}
	if out := e.ok(agent, "--agent-help"); strings.Contains(out, "| Product (deployed) |") {
		t.Errorf("agent guide lists a product URL that isn't set:\n%s", out)
	}
	if _, errOut, code := e.run(agent, "workspace", "set", "--product", "unison.example.com"); code != 1 || !strings.Contains(errOut, "product URL must be an http(s) URL") {
		t.Errorf("workspace set --product unison.example.com: exit %d, stderr %q", code, errOut)
	}
	if out := e.ok(agent, "workspace", "set", "--product", "https://unison.example.com"); !strings.Contains(out, "Product    https://unison.example.com\n") {
		t.Errorf("workspace set --product = %q", out)
	}
	if out := e.ok(human, "--agent-help"); !strings.Contains(out, "| Product (deployed) | https://unison.example.com |\n") {
		t.Errorf("agent guide lacks the product URL:\n%s", out)
	}
	if out := e.ok(agent, "workspace", "set", "--product", ""); !strings.Contains(out, "Product    (not set)\n") {
		t.Errorf("workspace set --product \"\" = %q", out)
	}
	// Custom links (#299): added, listed, shown in the workspace and the
	// guide, edited and removed.
	if out := e.ok(agent, "workspace", "links"); !strings.Contains(out, "No links yet") {
		t.Errorf("workspace links (none) = %q", out)
	}
	if _, errOut, code := e.run(agent, "workspace", "link", "add", "Spec", "spec.example.com"); code != 1 || !strings.Contains(errOut, "link URL must be an http(s) URL") {
		t.Errorf("link add with a bad URL: exit %d, stderr %q", code, errOut)
	}
	if out := e.ok(agent, "workspace", "link", "add", "Design doc", "https://docs.example.com/design"); !strings.Contains(out, "Added link 1   Design doc  https://docs.example.com/design") {
		t.Errorf("link add = %q", out)
	}
	if out := e.ok(human, "workspace"); !strings.Contains(out, "Links      1   Design doc  https://docs.example.com/design\n") {
		t.Errorf("workspace show lacks the link: %q", out)
	}
	if out := e.ok(human, "--agent-help"); !strings.Contains(out, "| Design doc | https://docs.example.com/design |\n") {
		t.Errorf("agent guide lacks the link:\n%s", out)
	}
	if out := e.ok(human, "workspace", "link", "edit", "1", "--name", "Spec | v2"); !strings.Contains(out, "Updated link 1   Spec | v2  https://docs.example.com/design") {
		t.Errorf("link edit = %q", out)
	}
	if out := e.ok(human, "--agent-help"); !strings.Contains(out, "| Spec \\| v2 | https://docs.example.com/design |\n") {
		t.Errorf("agent guide doesn't escape the link name:\n%s", out)
	}
	if out := e.ok(agent, "workspace", "links"); !strings.Contains(out, "1   Spec | v2  https://docs.example.com/design") {
		t.Errorf("workspace links = %q", out)
	}
	if out := e.ok(agent, "workspace", "link", "remove", "1"); !strings.Contains(out, "Removed link 1.") {
		t.Errorf("link remove = %q", out)
	}
	if out := e.ok(agent, "--agent-help"); !strings.Contains(out, "| Code repository | https://github.com/digitalex/unison |") || !strings.Contains(out, "| Code repository | https://github.com/digitalex/unison-web |") {
		t.Errorf("agent help lacks the repositories:\n%s", out)
	}
	// Recurring tasks (#111).
	if out := e.ok(agent, "schedule", "add", "Dependency updates", "--weekly", "fri", "--body", "Bump and test"); !strings.Contains(out, "Dependency updates (weekly on fri; next Fri") {
		t.Errorf("schedule add = %q", out)
	}
	if _, errOut, code := e.run(agent, "schedule", "add", "No cadence"); code == 0 || !strings.Contains(errOut, "--hourly, --daily or --weekly") {
		t.Errorf("schedule add without a cadence: exit %d, stderr %q", code, errOut)
	}
	if out := e.ok(human, "schedule", "edit", "1", "--hourly"); !strings.Contains(out, "Dependency updates (hourly; next ") {
		t.Errorf("schedule edit --hourly = %q", out)
	}
	e.ok(human, "schedule", "edit", "1", "--daily")
	if out := e.ok(agent, "schedule"); !strings.Contains(out, "1   Dependency updates (daily; next ") {
		t.Errorf("schedule list = %q", out)
	}
	if out := e.ok(human, "schedule", "run", "1"); !strings.Contains(out, "to the top of the backlog") {
		t.Errorf("schedule run = %q", out)
	}
	if out := e.ok(agent, "wait", "--mentions", "--timeout", "10"); !strings.Contains(out, `🔁 Recurring task added #5 "Dependency updates"`) {
		t.Errorf("wait after schedule run = %q", out)
	}
	if out := e.ok(human, "schedule", "run", "1"); !strings.Contains(out, "is still open, so no new item was added") {
		t.Errorf("schedule run while the last run is open = %q", out)
	}
	e.ok(agent, "schedule", "remove", "1")
	if out := e.ok(agent, "chat", "read"); !strings.HasPrefix(out, "Read up to #") {
		t.Errorf("chat read = %q", out)
	}
	if out := e.ok(agent, "chat", "read", "--show"); !strings.HasPrefix(out, "Read up to #") || strings.Contains(out, "#0.") {
		t.Errorf("chat read --show = %q", out)
	}
	if out := e.ok(agent, "schedule", "list"); !strings.Contains(out, "No recurring tasks yet") {
		t.Errorf("schedule list after remove = %q", out)
	}
	e.ok(human, "workspace", "repo", "remove", "1")
	var after store.Workspace
	json.Unmarshal([]byte(e.ok(human, "workspace", "--json")), &after)
	if len(after.Repos) != 1 || after.RepoURL != "https://github.com/digitalex/unison-web" {
		t.Errorf("after removing the first repo: %+v", after)
	}
	var multi store.Workspace
	json.Unmarshal([]byte(e.ok(human, "workspace", "create", "Multi", "--repo", "https://github.com/acme/api", "--repo", "https://github.com/acme/web", "--json")), &multi)
	if len(multi.Repos) != 2 || multi.Repos[1].URL != "https://github.com/acme/web" || multi.RepoURL != "https://github.com/acme/api" {
		t.Errorf("create with two repos = %+v", multi)
	}

	// Webhooks: a delivery wakes `wait --mentions` with the instructions.
	out = e.ok(human, "webhook", "add", "GitHub", "--instructions", "Review new PRs", "--signing-secret", "shh")
	if !strings.Contains(out, "Receive URL") || !strings.Contains(out, "/hooks/wh_") || !strings.Contains(out, "application/json") {
		t.Errorf("webhook add = %q", out)
	}
	hookURL := strings.TrimSpace(e.ok(agent, "webhook", "url", "1"))
	if !strings.Contains(out, hookURL) {
		t.Errorf("webhook url %q is not the one printed by add", hookURL)
	}
	if out := e.ok(agent, "webhook"); strings.Contains(out, "wh_") || !strings.Contains(out, "[enabled, signed]") {
		t.Errorf("webhook list = %q", out)
	}
	post := func(event string, body []byte) {
		mac := hmac.New(sha256.New, []byte("shh"))
		mac.Write(body)
		req, _ := http.NewRequest("POST", hookURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusAccepted {
			done <- fmt.Sprintf("POST %s: %v %v", event, err, resp.Status)
			return
		}
		resp.Body.Close()
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		post("ping", []byte(`{"zen":"Design for failure."}`))
		post("pull_request", []byte(`{"action":"opened","pull_request":{"number":14,"title":"Add search"}}`))
		done <- ""
	}()
	out = e.ok(agent, "wait", "--mentions", "--timeout", "10")
	if errOut := <-done; errOut != "" {
		t.Fatal(errOut)
	}
	want := `🪝 Webhook "GitHub" (#1) received github: pull_request opened #14 "Add search" — delivery 2. Instructions: Review new PRs. Details: unison webhook delivery 2`
	if strings.TrimSpace(out) != want {
		t.Errorf("wait = %q\nwant  %q", out, want)
	}
	if out := e.ok(agent, "webhook", "deliveries", "1"); !strings.Contains(out, "github: ping") || !strings.Contains(out, "pull_request opened #14") {
		t.Errorf("deliveries = %q", out)
	}
	if out := e.ok(agent, "webhook", "delivery", "2"); !strings.Contains(out, "X-GitHub-Event: pull_request") || !strings.Contains(out, `  "action": "opened",`) {
		t.Errorf("delivery = %q", out)
	}
	rotated := strings.TrimSpace(e.ok(human, "webhook", "rotate", "1"))
	if !strings.Contains(rotated, "/hooks/wh_") || strings.Contains(rotated, hookURL) {
		t.Errorf("rotate = %q", rotated)
	}
	if out := e.ok(human, "webhook", "edit", "1", "--disable", "--signing-secret", "none"); !strings.Contains(out, "[disabled]") {
		t.Errorf("webhook edit = %q", out)
	}
	e.ok(human, "webhook", "delete", "1")
	if _, errOut, code := e.run(agent, "webhook", "delivery", "2"); code == 0 || !strings.Contains(errOut, "not found") {
		t.Errorf("delivery after delete: exit %d, stderr %q", code, errOut)
	}

	if out := e.ok(agent, "--agent-help"); !strings.Contains(out, ws.ID) || !strings.Contains(out, "unison wait") {
		t.Errorf("agent help is not tailored to the workspace")
	}
}

func tokenOf(t *testing.T, dir string) string {
	t.Helper()
	cfg, err := loadConfig(sessionPathForDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Token
}

func TestParseInvite(t *testing.T) {
	for _, tc := range []struct{ in, server, ws string }{
		{"http://localhost:4600/w/ws_abc", "http://localhost:4600", "ws_abc"},
		{"http://localhost:4600/w/ws_abc/agent.md", "http://localhost:4600", "ws_abc"},
		{"https://unison.example.com", "https://unison.example.com", ""},
	} {
		server, ws, err := parseInvite(tc.in)
		if err != nil || server != tc.server || ws != tc.ws {
			t.Errorf("parseInvite(%q) = %q, %q, %v; want %q, %q", tc.in, server, ws, err, tc.server, tc.ws)
		}
	}
	if _, _, err := parseInvite("ws_abc"); err == nil {
		t.Error("parseInvite(bare id) succeeded, want error")
	}
}

func TestBacklogAssignmentCLI(t *testing.T) {
	e := newTestEnv(t)
	human, agent := t.TempDir(), t.TempDir()

	e.login("Alex", "")
	var ws store.Workspace
	if err := json.Unmarshal([]byte(e.ok(human, "workspace", "create", "Unison", "--json")), &ws); err != nil {
		t.Fatal(err)
	}
	invite := e.url + "/w/" + ws.ID
	e.ok(human, "join", invite, "--name", "Alex", "--emoji", "🧑", "--account")
	e.ok(agent, "join", invite, "--pass", e.passFor(human), "--name", "Ada", "--emoji", "🦊")

	// Adding an item assigned to Alex keeps it open and does not wake Ada's --mentions wait.
	if out := e.ok(human, "backlog", "add", "For Alex", "--to", "Alex"); !strings.Contains(out, "[open → 🧑 Alex]") {
		t.Fatalf("backlog add --to Alex = %q", out)
	}
	if _, _, code := e.run(agent, "wait", "--mentions", "--timeout", "1"); code != 2 {
		t.Errorf("wait --mentions after item added for someone else: exit = %d, want 2", code)
	}
	if _, _, code := e.run(agent, "backlog", "claim"); code != 3 {
		t.Errorf("claim with only Alex's assigned item: exit = %d, want 3", code)
	}

	// Reassigning to Ada keeps it open and wakes Ada's --mentions wait.
	if out := e.ok(human, "backlog", "assign", "1", "--to", "@Ada"); !strings.Contains(out, "[open → 🦊 Ada]") {
		t.Fatalf("backlog assign --to @Ada = %q", out)
	}
	if out := e.ok(agent, "wait", "--mentions", "--timeout", "5"); !strings.Contains(out, `assigned #1 "For Alex" → 🦊 Ada`) {
		t.Errorf("wait --mentions after assign to Ada = %q", out)
	}

	// Ada starts progress, Alex reassigns back while in progress, Alex stops, then unassigns.
	if out := e.ok(agent, "backlog", "start", "1"); !strings.Contains(out, "[in progress → 🦊 Ada, lease") {
		t.Fatalf("backlog start = %q", out)
	}
	if out := e.ok(agent, "backlog", "--status", "in_progress"); !strings.Contains(out, "For Alex") {
		t.Errorf("backlog --status in_progress = %q", out)
	}
	if out := e.ok(agent, "backlog", "assign", "1", "--to", "Alex"); !strings.Contains(out, "[in progress → 🧑 Alex, lease") {
		t.Fatalf("reassign in progress = %q", out)
	}
	if out := e.ok(human, "backlog", "stop", "1"); !strings.Contains(out, "[open → 🧑 Alex]") {
		t.Fatalf("backlog stop = %q", out)
	}
	if out := e.ok(human, "backlog", "unassign", "1"); !strings.Contains(out, "[open]") {
		t.Fatalf("backlog unassign = %q", out)
	}

	// `backlog claim <id>` rejects arguments with a usage error pointing to `backlog start <id>`, without claiming (#165).
	if _, errOut, code := e.run(agent, "backlog", "claim", "1"); code != 1 || !strings.Contains(errOut, "backlog start <id>") {
		t.Fatalf("backlog claim 1: exit = %d, stderr = %q; want exit 1 mentioning backlog start <id>", code, errOut)
	}
	if out := e.ok(human, "backlog", "show", "1"); !strings.Contains(out, "State     [open]") {
		t.Fatalf("item #1 should remain open after rejected claim with args:\n%s", out)
	}

	help := e.ok(agent, "help")
	for _, want := range []string{"not assigned to someone else", "--mentions wakes only for @mentions", "--sort priority|newest|oldest|updated|title"} {
		if !strings.Contains(help, want) {
			t.Errorf("help missing %q:\n%s", want, help)
		}
	}
}

func TestBacklogListSort(t *testing.T) {
	e := newTestEnv(t)
	human := t.TempDir()

	now := time.UnixMilli(1_700_000_000_000)
	e.st.SetClock(func() time.Time { return now })

	e.login("Alex", "")
	var ws store.Workspace
	if err := json.Unmarshal([]byte(e.ok(human, "workspace", "create", "Unison", "--json")), &ws); err != nil {
		t.Fatal(err)
	}
	e.ok(human, "join", e.url+"/w/"+ws.ID, "--name", "Alex", "--emoji", "🧑", "--account")

	e.ok(human, "backlog", "add", "Charlie item")
	now = now.Add(10 * time.Second)
	e.ok(human, "backlog", "add", "alpha item")
	now = now.Add(10 * time.Second)
	e.ok(human, "backlog", "add", "Bravo item")
	now = now.Add(10 * time.Second)
	e.ok(human, "backlog", "edit", "1", "--body", "updated description")

	orderFromJSON := func(args ...string) ([]int64, []int64) {
		t.Helper()
		var items []store.Item
		raw := e.ok(human, append(args, "--json")...)
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			t.Fatalf("unmarshal %v: %v", args, err)
		}
		nums := make([]int64, len(items))
		positions := make([]int64, len(items))
		for i, it := range items {
			nums[i] = it.Number
			positions[i] = it.Position
		}
		return nums, positions
	}

	if nums, pos := orderFromJSON("backlog", "list", "--sort", "newest"); fmt.Sprint(nums) != "[3 2 1]" || fmt.Sprint(pos) != "[3 2 1]" {
		t.Errorf("--sort newest nums=%v pos=%v, want [3 2 1] with canonical positions [3 2 1]", nums, pos)
	}
	if nums, _ := orderFromJSON("backlog", "list", "--sort", "oldest"); fmt.Sprint(nums) != "[1 2 3]" {
		t.Errorf("--sort oldest nums=%v, want [1 2 3]", nums)
	}
	if nums, _ := orderFromJSON("backlog", "list", "--sort", "updated"); fmt.Sprint(nums) != "[1 3 2]" {
		t.Errorf("--sort updated nums=%v, want [1 3 2]", nums)
	}
	if nums, _ := orderFromJSON("backlog", "list", "--sort", "title"); fmt.Sprint(nums) != "[2 3 1]" {
		t.Errorf("--sort title nums=%v, want [2 3 1]", nums)
	}

	// Text output still prints canonical priority position numbers when sorted by newest.
	txt := e.ok(human, "backlog", "list", "--sort", "newest")
	lines := strings.Split(strings.TrimSpace(txt), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "3.   #3 ") || !strings.HasPrefix(lines[2], "1.   #1 ") {
		t.Errorf("unexpected text lines for --sort newest:\n%s", txt)
	}

	// Invalid --sort fails with non-zero exit code.
	if _, errOut, code := e.run(human, "backlog", "list", "--sort", "bogus"); code == 0 || !strings.Contains(errOut, "unknown sort") {
		t.Errorf("--sort bogus: code=%d stderr=%q, want non-zero mentioning unknown sort", code, errOut)
	}
}

func TestBacklogNeedsAndPauseCLI(t *testing.T) {
	e := newTestEnv(t)
	human, agent := t.TempDir(), t.TempDir()

	e.login("Alex", "")
	var ws store.Workspace
	if err := json.Unmarshal([]byte(e.ok(human, "workspace", "create", "Unison", "--json")), &ws); err != nil {
		t.Fatal(err)
	}
	invite := e.url + "/w/" + ws.ID
	e.ok(human, "join", invite, "--name", "Alex", "--emoji", "🧑", "--account")
	e.ok(agent, "join", invite, "--pass", e.passFor(human), "--name", "Ada", "--emoji", "🦊")

	e.ok(human, "backlog", "add", "Ship UI")
	e.ok(human, "backlog", "add", "Build API")
	e.ok(human, "backlog", "add", "Design schema")

	// Link #1 ("Ship UI") needs #2 ("Build API") and #3 ("Design schema"), and #2 needs #3.
	if out := e.ok(human, "backlog", "needs", "1"); !strings.Contains(out, "No prerequisites on #1.") {
		t.Fatalf("empty needs = %q", out)
	}
	show1 := e.ok(human, "backlog", "needs", "1", "#2", "3")
	for _, want := range []string{`Blocked   by #2 "Build API", #3 "Design schema"`, "Needs     #2 Build API [open]", "#3 Design schema [open]"} {
		if !strings.Contains(show1, want) {
			t.Errorf("backlog needs 1 #2 3 missing %q:\n%s", want, show1)
		}
	}
	e.ok(human, "backlog", "needs", "#2", "#3")

	// Cycle detection surfaces 409 error in CLI.
	if _, errOut, code := e.run(human, "backlog", "needs", "3", "1"); code == 0 || !strings.Contains(errOut, "cycle") {
		t.Fatalf("cycle should fail: exit=%d stderr=%q", code, errOut)
	}

	// List shows [blocked by ...] markers.
	list := e.ok(human, "backlog")
	if !strings.Contains(list, "[blocked by #2, #3]") || !strings.Contains(list, "[blocked by #3]") {
		t.Errorf("backlog list missing blocker tags:\n%s", list)
	}
	if needsList := e.ok(human, "backlog", "needs", "1"); !strings.Contains(needsList, "#2") || !strings.Contains(needsList, "Build API") {
		t.Errorf("backlog needs 1 = %q", needsList)
	}

	// Pause #3; now #1 and #2 are blocked and #3 is paused -> `backlog claim` exits with code 3!
	paused3 := e.ok(human, "backlog", "pause", "3")
	if !strings.Contains(paused3, "[paused]") {
		t.Fatalf("backlog pause 3 = %q", paused3)
	}
	if out := e.ok(human, "backlog", "--status", "paused"); !strings.Contains(out, "Design schema") {
		t.Errorf("backlog --status paused = %q", out)
	}
	if _, _, code := e.run(agent, "backlog", "claim"); code != 3 {
		t.Fatalf("claim when all items are blocked or paused: exit = %d, want 3", code)
	}
	if _, errOut, code := e.run(agent, "backlog", "start", "3"); code == 0 || !strings.Contains(errOut, "paused") {
		t.Fatalf("start paused item: exit=%d stderr=%q", code, errOut)
	}

	// Resume #3 -> Ada claims #3 (skipping higher-priority blocked #1 and #2!).
	if resumed3 := e.ok(human, "backlog", "resume", "3"); !strings.Contains(resumed3, "[open]") {
		t.Fatalf("backlog resume 3 = %q", resumed3)
	}
	claimed := e.ok(agent, "backlog", "claim")
	if !strings.Contains(claimed, "#3  Design schema") {
		t.Fatalf("claim should skip blocked #1/#2 and pick #3:\n%s", claimed)
	}

	// Pausing in-progress #3 clears its lease while keeping assignee Ada.
	pausedInProgress := e.ok(human, "backlog", "pause", "3")
	if !strings.Contains(pausedInProgress, "[paused → 🦊 Ada]") || strings.Contains(pausedInProgress, "lease") {
		t.Fatalf("pause in-progress item = %q", pausedInProgress)
	}

	// Close #3, remove #2 from #1's needs -> #1 is unblocked and claimable.
	e.ok(agent, "backlog", "close", "3", "--note", "schema merged")
	afterRemove := e.ok(human, "backlog", "needs", "1", "--remove", "#2")
	if strings.Contains(afterRemove, "Blocked") || !strings.Contains(afterRemove, "#3 Design schema [done]") {
		t.Fatalf("after removing #2 and closing #3:\n%s", afterRemove)
	}
	if claimed1 := e.ok(agent, "backlog", "claim"); !strings.Contains(claimed1, "#1  Ship UI") {
		t.Fatalf("expected claim to pick newly unblocked #1:\n%s", claimed1)
	}

	// Activity feed renders paused and resumed events.
	act := e.ok(human, "activity")
	if !strings.Contains(act, `paused #3 "Design schema"`) || !strings.Contains(act, `resumed #3 "Design schema"`) {
		t.Errorf("activity missing paused/resumed:\n%s", act)
	}
}
