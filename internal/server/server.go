// Package server is Unison's HTTP API server. It also serves the web UI and
// the agent doorway (`/agent.md`).
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitalex/unison/internal/analytics"
	"github.com/digitalex/unison/internal/guide"
	"github.com/digitalex/unison/internal/push"
	"github.com/digitalex/unison/internal/store"
)

// Server handles Unison's HTTP API.
type Server struct {
	store *store.Store
	web   fs.FS
	mux   *http.ServeMux
	// ws holds the workspace routes; it is reachable only through gate.
	ws       *http.ServeMux
	wsRoutes []string // their patterns (the route-walk test checks each)

	// notify holds a channel per workspace with waiters; it is closed (and
	// dropped) when that workspace records events, waking its long-polls
	// (`unison wait`) and SSE streams. The broadcast is in-process, so every
	// client must reach the same server: deployments run a single instance
	// (Cloud Run max-instances=1), even with Postgres.
	mu     sync.Mutex
	notify map[string]chan struct{}

	authCfg AuthConfig

	// pusher sends push notifications (push.go); nil when disabled.
	pusher  push.Sender
	pushing sync.WaitGroup

	// tracker sends analytics events (analytics.go); nil when disabled.
	tracker  analytics.Sender
	tracking sync.WaitGroup

	// reviews caches each workspace's Pending review list (reviews.go).
	reviews reviewCache
	// reviewFails slows down guessing the App Review code (review.go).
	reviewFails reviewLimiter

	version    string
	webVersion string
	indexHTML  []byte

	mcpHandler http.Handler
}

// SetVersion sets the build version advertised by X-Unison-Version and /api/version.
func (s *Server) SetVersion(v string) { s.version = v }

func isStampedVersion(v string) bool {
	return v != "" && v != "dev" && !strings.HasPrefix(v, "dev-")
}

// New returns a Server backed by st. web holds the built UI (index.html at
// its root) and may be nil.
func New(st *store.Store, web fs.FS) *Server {
	s := &Server{store: st, web: web, mux: http.NewServeMux(), ws: http.NewServeMux(), notify: map[string]chan struct{}{},
		reviewFails: reviewLimiter{retry: reviewRetry}}
	s.webVersion, s.indexHTML = prepareWebAssets(web)
	s.SetAuth(AuthConfig{})
	s.initMCP()
	s.routes()
	return s
}

var assetAttrRe = regexp.MustCompile(`((?:src|href)="/assets/[^"?]+)(")`)

func prepareWebAssets(web fs.FS) (string, []byte) {
	if web == nil {
		return "", nil
	}
	var paths []string
	_ = fs.WalkDir(web, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, p)
		}
		return nil
	})
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		fmt.Fprintf(h, "%s\x00", p)
		if f, err := web.Open(p); err == nil {
			_, _ = io.Copy(h, f)
			f.Close()
		}
	}
	ver := fmt.Sprintf("%x", h.Sum(nil))[:12]
	raw, err := fs.ReadFile(web, "index.html")
	if err != nil {
		return ver, nil
	}
	rewritten := assetAttrRe.ReplaceAllString(string(raw), `$1?v=`+ver+`$2`)
	return ver, []byte(rewritten)
}

// statusClientClosedRequest is the non-standard HTTP status for a client
// disconnecting before the server finishes (#320).
const statusClientClosedRequest = 499

const slowRequestThreshold = 2 * time.Second

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func formatRequestRoute(method, pattern, path string) string {
	route := pattern
	if route == "" {
		route = path
	}
	if strings.HasPrefix(route, method+" ") {
		return route
	}
	return method + " " + route
}

func isStreamingOrLongPoll(path string) bool {
	return strings.HasSuffix(path, "/events") || strings.HasSuffix(path, "/stream") || strings.HasSuffix(path, "/mcp") || path == "/download/unison"
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isStampedVersion(s.version) && strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("X-Unison-Version", s.version)
	}
	start := time.Now()
	rw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rw, r)
	dur := time.Since(start)
	route := formatRequestRoute(r.Method, r.Pattern, r.URL.Path)
	if rw.status >= 500 {
		log.Printf("WARN %s status=%d dur=%s", route, rw.status, dur.Round(time.Millisecond))
	} else if !isStreamingOrLongPoll(r.URL.Path) && dur > slowRequestThreshold {
		log.Printf("WARN slow %s status=%d dur=%s", route, rw.status, dur.Round(time.Millisecond))
	}
}

// RunLeaseSweeper releases expired backlog leases every interval until ctx
// is done, so clients watching the stream see items return to the queue. It
// also turns due recurring schedules into backlog items (#112).
// (Expiry is also applied lazily on every backlog read and write.)
func (s *Server) RunLeaseSweeper(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			evs, err := s.store.ExpireLeases(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("lease sweeper: %v", err)
			}
			s.published(evs)
			// Due recurring tasks become backlog items on the same tick (#112).
			evs, err = s.store.MaterializeSchedules(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("schedule sweeper: %v", err)
			}
			if n := countEventType(evs, "backlog.added"); n > 0 {
				log.Printf("INFO materialized %d scheduled backlog item(s)", n)
			}
			s.published(evs)
		}
	}
}

func countEventType(evs []store.Event, typ string) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func (s *Server) routes() {
	const ws = "/api/workspaces/{ws}"
	m := s.mux
	m.HandleFunc("GET /api/workspaces", s.listWorkspaces)
	m.HandleFunc("POST /api/workspaces", s.createWorkspace)
	// Counts only, for the landing page: no sign-in (#301). The literal path
	// wins over {ws} below, and no workspace id is ever "stats".
	m.HandleFunc("GET /api/workspaces/stats", s.workspaceStats)
	m.HandleFunc("GET /api/version", s.getVersion)
	// Everything under a workspace goes through the gate (gate.go)...
	m.Handle(ws, s.gate(s.ws))
	m.Handle(ws+"/", s.gate(s.ws))
	// ...except joining, which is how you get in, and the doorway.
	m.HandleFunc("POST "+ws+"/join", s.join)
	m.HandleFunc("GET /agent.md", s.doorway)
	m.HandleFunc("GET /w/{ws}/agent.md", s.doorway)
	m.HandleFunc("POST /hooks/{token}", s.receiveHook)
	m.HandleFunc("GET /download/unison", s.download)
	m.HandleFunc("/mcp", s.serveMCP)
	m.HandleFunc("/w/{ws}/mcp", s.serveMCP)
	s.mcpOAuthRoutes()
	s.authRoutes()
	m.HandleFunc("/", s.serveWeb)

	h := s.handleWS
	h("GET "+ws, s.getWorkspace)
	h("PATCH "+ws, s.auth(s.updateWorkspace))
	h("DELETE "+ws, s.deleteWorkspace)
	h("GET "+ws+"/instructions", s.getWorkspaceInstructions)
	h("PUT "+ws+"/instructions", s.auth(s.updateWorkspaceInstructions))
	h("GET "+ws+"/repos", s.listRepos)
	h("POST "+ws+"/repos", s.auth(s.addRepo))
	h("PATCH "+ws+"/repos/{id}", s.auth(s.editRepo))
	h("DELETE "+ws+"/repos/{id}", s.auth(s.removeRepo))
	h("GET "+ws+"/links", s.listLinks)
	h("POST "+ws+"/links", s.auth(s.addLink))
	h("PATCH "+ws+"/links/{id}", s.auth(s.editLink))
	h("DELETE "+ws+"/links/{id}", s.auth(s.removeLink))
	h("GET "+ws+"/reviews", s.listReviews)
	h("GET "+ws+"/schedules", s.listSchedules)
	h("POST "+ws+"/schedules", s.auth(s.addSchedule))
	h("PATCH "+ws+"/schedules/{id}", s.auth(s.editSchedule))
	h("DELETE "+ws+"/schedules/{id}", s.auth(s.removeSchedule))
	h("POST "+ws+"/schedules/{id}/run", s.auth(s.runSchedule))
	h("GET "+ws+"/me", s.auth(s.me))
	h("PATCH "+ws+"/me", s.auth(s.updateMe))
	h("POST "+ws+"/passes", s.requireUser(s.mintPass))
	h("POST "+ws+"/passes/prompt", s.requireUser(s.passPrompt))
	h("GET "+ws+"/members", s.listMembers)
	h("DELETE "+ws+"/members/{user}", s.requireUser(s.removeMember))
	h("GET "+ws+"/invites", s.listInvites)
	h("POST "+ws+"/invites", s.requireUser(s.createInvite))
	h("DELETE "+ws+"/invites/{id}", s.requireUser(s.revokeInvite))
	h("GET "+ws+"/participants", s.listParticipants)
	h("GET "+ws+"/messages", s.listMessages)
	h("POST "+ws+"/messages", s.auth(s.postMessage))
	h("GET "+ws+"/read", s.auth(s.getRead))
	h("PUT "+ws+"/read", s.auth(s.markRead))
	h("GET "+ws+"/actions", s.auth(s.listActions))
	h("GET "+ws+"/messages/{id}", s.getMessage)
	h("PUT "+ws+"/messages/{id}/reactions/{emoji}", s.auth(s.react(true)))
	h("DELETE "+ws+"/messages/{id}/reactions/{emoji}", s.auth(s.react(false)))
	h("POST "+ws+"/messages/{id}/done", s.auth(s.markDone(true)))
	h("DELETE "+ws+"/messages/{id}/done", s.auth(s.markDone(false)))
	h("GET "+ws+"/todos", s.listTodos)
	h("POST "+ws+"/todos", s.auth(s.createTodo))
	h("GET "+ws+"/todos/{id}", s.getTodo)
	h("PATCH "+ws+"/todos/{id}", s.auth(s.updateTodo))
	h("POST "+ws+"/todos/{id}/done", s.auth(s.doneTodo))
	h("POST "+ws+"/todos/{id}/reopen", s.auth(s.reopenTodo))
	h("POST "+ws+"/todos/{id}/snooze", s.auth(s.snoozeTodo))
	h("DELETE "+ws+"/todos/{id}", s.auth(s.deleteTodo))
	h("GET "+ws+"/sections", s.listSections)
	h("POST "+ws+"/sections", s.auth(s.addSection))
	h("PATCH "+ws+"/sections/{id}", s.auth(s.editSection))
	h("POST "+ws+"/sections/{id}/move", s.auth(s.moveSection))
	h("DELETE "+ws+"/sections/{id}", s.auth(s.deleteSection))
	h("GET "+ws+"/backlog", s.listBacklog)
	h("POST "+ws+"/backlog", s.auth(s.addItem))
	h("POST "+ws+"/backlog/claim", s.auth(s.claimNext))
	h("GET "+ws+"/backlog/{id}", s.getItem)
	h("PATCH "+ws+"/backlog/{id}", s.auth(s.updateItem))
	h("DELETE "+ws+"/backlog/{id}", s.auth(s.deleteItem))
	h("POST "+ws+"/backlog/{id}/move", s.auth(s.moveItem))
	h("POST "+ws+"/backlog/{id}/assign", s.auth(s.assignItem))
	h("POST "+ws+"/backlog/{id}/start", s.auth(s.startItem))
	h("POST "+ws+"/backlog/{id}/stop", s.auth(s.stopItem))
	h("POST "+ws+"/backlog/{id}/pause", s.auth(s.pauseItem))
	h("POST "+ws+"/backlog/{id}/resume", s.auth(s.resumeItem))
	h("POST "+ws+"/backlog/{id}/release", s.auth(s.releaseItem))
	h("POST "+ws+"/backlog/{id}/close", s.auth(s.closeItem))
	h("POST "+ws+"/backlog/{id}/reopen", s.auth(s.reopenItem))
	h("POST "+ws+"/backlog/{id}/answer", s.auth(s.answerItem))
	h("GET "+ws+"/backlog/{id}/comments", s.listComments)
	h("GET "+ws+"/backlog/{id}/messages", s.listItemMessages)
	h("POST "+ws+"/backlog/{id}/comments", s.auth(s.addComment))
	h("DELETE "+ws+"/backlog/{id}/comments/{cid}", s.auth(s.deleteComment))
	h("POST "+ws+"/backlog/{id}/prs", s.auth(s.linkPR))
	h("DELETE "+ws+"/backlog/{id}/prs", s.auth(s.unlinkPR))
	h("GET "+ws+"/backlog/{id}/needs", s.listItemNeeds)
	h("POST "+ws+"/backlog/{id}/needs", s.auth(s.addItemNeeds))
	h("DELETE "+ws+"/backlog/{id}/needs", s.auth(s.removeItemNeed))
	h("DELETE "+ws+"/backlog/{id}/needs/{need}", s.auth(s.removeItemNeedByPath))
	h("GET "+ws+"/ideas", s.listIdeas)
	h("POST "+ws+"/ideas", s.auth(s.addIdea))
	h("GET "+ws+"/ideas/{id}", s.getIdea)
	h("PATCH "+ws+"/ideas/{id}", s.auth(s.updateIdea))
	h("DELETE "+ws+"/ideas/{id}", s.auth(s.deleteIdea))
	h("POST "+ws+"/ideas/{id}/promote", s.auth(s.promoteIdea))
	h("GET "+ws+"/ideas/{id}/comments", s.listIdeaComments)
	h("POST "+ws+"/ideas/{id}/comments", s.auth(s.addIdeaComment))
	h("DELETE "+ws+"/ideas/{id}/comments/{cid}", s.auth(s.deleteIdeaComment))
	h("GET "+ws+"/feedback", s.listFeedback)
	h("POST "+ws+"/feedback", s.auth(s.createFeedback))
	h("GET "+ws+"/feedback/{id}", s.getFeedback)
	h("PATCH "+ws+"/feedback/{id}", s.auth(s.updateFeedback))
	h("POST "+ws+"/feedback/{id}/promote", s.auth(s.promoteFeedback))
	h("POST "+ws+"/feedback/{id}/dismiss", s.auth(s.dismissFeedback))
	h("POST "+ws+"/feedback/{id}/reopen", s.auth(s.reopenFeedback))
	h("DELETE "+ws+"/feedback/{id}", s.auth(s.deleteFeedback))
	h("GET "+ws+"/webhooks", s.listWebhooks)
	h("POST "+ws+"/webhooks", s.auth(s.addWebhook))
	h("GET "+ws+"/webhooks/{id}", s.getWebhook)
	h("PATCH "+ws+"/webhooks/{id}", s.auth(s.editWebhook))
	h("DELETE "+ws+"/webhooks/{id}", s.auth(s.deleteWebhook))
	h("POST "+ws+"/webhooks/{id}/rotate", s.auth(s.rotateWebhook))
	h("GET "+ws+"/webhooks/{id}/secret", s.auth(s.webhookSecret))
	h("GET "+ws+"/webhooks/{id}/deliveries", s.listDeliveries)
	h("GET "+ws+"/deliveries/{id}", s.auth(s.getDelivery))
	h("POST "+ws+"/images", s.auth(s.uploadImage))
	h("GET "+ws+"/images/{id}", s.getImage)
	h("GET "+ws+"/artifacts", s.listArtifacts)
	h("POST "+ws+"/artifacts", s.auth(s.uploadArtifact))
	h("GET "+ws+"/artifacts/{file}", s.getArtifact)
	h("PUT "+ws+"/artifacts/{file}", s.auth(s.replaceArtifact))
	h("PATCH "+ws+"/artifacts/{file}", s.auth(s.patchArtifact))
	h("DELETE "+ws+"/artifacts/{file}", s.auth(s.deleteArtifact))
	h("GET "+ws+"/events", s.events)
	h("GET "+ws+"/events/peek", s.auth(s.peek))
	h("GET "+ws+"/activity", s.listActivity)
	h("GET "+ws+"/stream", s.stream)
}

// handleWS registers a workspace route behind the gate.
func (s *Server) handleWS(pattern string, h http.HandlerFunc) {
	s.ws.HandleFunc(pattern, h)
	s.wsRoutes = append(s.wsRoutes, pattern)
}

// ---- Plumbing ----

// published wakes everyone waiting for events in the events' workspaces.
func (s *Server) published(evs []store.Event) {
	if len(evs) == 0 {
		return
	}
	for _, e := range evs {
		s.wake(e.WorkspaceID)
	}
	s.pushEvents(evs)
}

// wake wakes everyone waiting for events in workspace wsID.
func (s *Server) wake(wsID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.notify[wsID]; ok {
		close(ch)
		delete(s.notify, wsID)
	}
}

// waitChan returns a channel that is closed when workspace wsID next
// records events.
func (s *Server) waitChan(wsID string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.notify[wsID]
	if !ok {
		ch = make(chan struct{})
		s.notify[wsID] = ch
	}
	return ch
}

type ctxKey struct{}

func token(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return r.URL.Query().Get("token")
}

// touch records activity, at most every few seconds per participant.
func (s *Server) touch(ctx context.Context, p *store.Participant) {
	if time.Since(time.UnixMilli(p.LastSeenAt)) < 5*time.Second {
		return
	}
	if err := s.store.Touch(ctx, p.ID); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("touch participant %d: %v", p.ID, err)
	}
}

// countsAsActivity says whether a request keeps an agent logged in (see
// store.AgentIdleTimeout). Every authenticated request counts, waiting for
// events (long polls, the event stream) included: only agents that stopped
// making requests altogether, offline or stalled, are logged out. This is
// the one place to change that (e.g. to `return !listening(r)`).
func countsAsActivity(*http.Request) bool { return true }

// markActive records an agent's activity (throttled in the store).
func (s *Server) markActive(r *http.Request, p *store.Participant) {
	if !countsAsActivity(r) {
		return
	}
	if err := s.store.MarkActive(r.Context(), p); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("mark participant %d active: %v", p.ID, err)
	}
}

func actor(r *http.Request) *store.Participant {
	return r.Context().Value(ctxKey{}).(*store.Participant)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, store.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, context.Canceled):
		writeError(w, statusClientClosedRequest, "client closed request")
	default:
		log.Printf("internal error: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// respond writes v (or err) and publishes events.
func (s *Server) respond(w http.ResponseWriter, status int, v any, evs []store.Event, err error) {
	if err != nil {
		storeError(w, err)
		return
	}
	s.published(evs)
	writeJSON(w, status, v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.ContentLength == 0 {
		return true
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) { return pathInt(w, r, "id") }

func pathInt(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimPrefix(r.PathValue(name), "#"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return 0, false
	}
	return id, true
}

// ---- Workspaces ----

// listWorkspaces lists the caller's workspaces (all of them in open mode).
func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	if s.authCfg.Open {
		list, err := s.store.ListWorkspaces(r.Context())
		s.respond(w, http.StatusOK, list, nil, err)
		return
	}
	a, err := s.currentUser(r)
	if err != nil {
		writeErrorCode(w, http.StatusUnauthorized, codeSignIn, "sign in to see your workspaces")
		return
	}
	list, err := s.store.ListWorkspacesFor(r.Context(), a.user.ID)
	s.respond(w, http.StatusOK, list, nil, err)
}

// workspaceStats is public: how many workspaces there are and how many are
// new, never which ones (#301).
func (s *Server) workspaceStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.WorkspaceStats(r.Context())
	s.respond(w, http.StatusOK, st, nil, err)
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string            `json:"name"`
		RepoURL          string            `json:"repo_url"`
		Repos            []store.RepoInput `json:"repos"`
		CanvasURL        string            `json:"canvas_url"`
		Instructions     string            `json:"instructions"`
		InstructionsPath string            `json:"instructions_path"`
	}
	creator, ok := s.mayCreateWorkspace(w, r)
	if !ok || !decode(w, r, &req) {
		return
	}
	nw := store.NewWorkspace{
		Name:             req.Name,
		RepoURL:          req.RepoURL,
		CanvasURL:        req.CanvasURL,
		Repos:            req.Repos,
		Instructions:     req.Instructions,
		InstructionsPath: req.InstructionsPath,
	}
	var creatorID int64
	if creator != nil {
		creatorID = creator.ID
	}
	ws, evs, err := s.store.CreateWorkspaceWith(r.Context(), creatorID, nw)
	if creator != nil {
		s.trackRepos(evs, userActor(creator.ID))
	}
	s.respond(w, http.StatusCreated, ws, evs, err)
}

func (s *Server) getWorkspace(w http.ResponseWriter, r *http.Request) {
	ws, err := s.store.GetWorkspace(r.Context(), r.PathValue("ws"))
	s.respond(w, http.StatusOK, ws, nil, err)
}

func (s *Server) updateWorkspace(w http.ResponseWriter, r *http.Request) {
	var p store.WorkspacePatch
	if !decode(w, r, &p) {
		return
	}
	ws, evs, err := s.store.UpdateWorkspace(r.Context(), r.PathValue("ws"), actor(r).ID, p)
	s.trackRepos(evs, participantActor(actor(r)))
	s.respond(w, http.StatusOK, ws, evs, err)
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	wsID := r.PathValue("ws")
	if participantToken(r) != "" {
		writeError(w, http.StatusForbidden, "agents cannot delete workspaces")
		return
	}
	if !s.authCfg.Open && viewer(r).user == nil {
		writeErrorCode(w, http.StatusUnauthorized, codeSignIn, "sign in to delete a workspace")
		return
	}
	var by int64
	if u := viewer(r).user; u != nil {
		by = u.ID
	}
	if err := s.store.DeleteWorkspace(r.Context(), wsID, by); err != nil {
		storeError(w, err)
		return
	}
	s.wake(wsID)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": wsID})
}

// ---- Repositories ----

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListRepos(r.Context(), r.PathValue("ws"))
	s.respond(w, http.StatusOK, list, nil, err)
}

func (s *Server) addRepo(w http.ResponseWriter, r *http.Request) {
	var req store.RepoInput
	if !decode(w, r, &req) {
		return
	}
	repo, evs, err := s.store.AddRepo(r.Context(), actor(r), req)
	s.trackRepos(evs, participantActor(actor(r)))
	s.respond(w, http.StatusCreated, repo, evs, err)
}

func (s *Server) editRepo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var p store.RepoPatch
	if !ok || !decode(w, r, &p) {
		return
	}
	repo, evs, err := s.store.EditRepo(r.Context(), actor(r), id, p)
	s.respond(w, http.StatusOK, repo, evs, err)
}

func (s *Server) removeRepo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	evs, err := s.store.RemoveRepo(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, map[string]any{"deleted": id}, evs, err)
}

// ---- Custom links (#299) ----

func (s *Server) listLinks(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListLinks(r.Context(), r.PathValue("ws"))
	s.respond(w, http.StatusOK, list, nil, err)
}

func (s *Server) addLink(w http.ResponseWriter, r *http.Request) {
	var req store.LinkInput
	if !decode(w, r, &req) {
		return
	}
	link, evs, err := s.store.AddLink(r.Context(), actor(r), req)
	s.respond(w, http.StatusCreated, link, evs, err)
}

func (s *Server) editLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var p store.LinkPatch
	if !ok || !decode(w, r, &p) {
		return
	}
	link, evs, err := s.store.EditLink(r.Context(), actor(r), id, p)
	s.respond(w, http.StatusOK, link, evs, err)
}

func (s *Server) removeLink(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	evs, err := s.store.RemoveLink(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, map[string]any{"deleted": id}, evs, err)
}

// ---- Recurring tasks ----

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListSchedules(r.Context(), r.PathValue("ws"))
	s.respond(w, http.StatusOK, list, nil, err)
}

func (s *Server) addSchedule(w http.ResponseWriter, r *http.Request) {
	var req store.ScheduleInput
	if !decode(w, r, &req) {
		return
	}
	sc, evs, err := s.store.AddSchedule(r.Context(), actor(r), req)
	s.respond(w, http.StatusCreated, sc, evs, err)
}

func (s *Server) editSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var p store.SchedulePatch
	if !ok || !decode(w, r, &p) {
		return
	}
	sc, evs, err := s.store.EditSchedule(r.Context(), actor(r), id, p)
	s.respond(w, http.StatusOK, sc, evs, err)
}

func (s *Server) removeSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	evs, err := s.store.RemoveSchedule(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, map[string]any{"deleted": id}, evs, err)
}

func (s *Server) runSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, added, evs, err := s.store.RunSchedule(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, map[string]any{"item": it, "added": added}, evs, err)
}

// ---- Read marker (#124) ----

func (s *Server) getRead(w http.ResponseWriter, r *http.Request) {
	upTo, err := s.store.ReadUpTo(r.Context(), actor(r))
	s.respond(w, http.StatusOK, map[string]int64{"up_to": upTo}, nil, err)
}

func (s *Server) markRead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UpTo int64 `json:"up_to"`
	}
	if !decode(w, r, &req) {
		return
	}
	p := actor(r)
	upTo, notified, err := s.store.MarkRead(r.Context(), p, req.UpTo)
	if err == nil && notified {
		s.pushRead(p, upTo)
	}
	s.respond(w, http.StatusOK, map[string]int64{"up_to": upTo}, nil, err)
}

// ---- Participants ----

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Emoji  string `json:"emoji"`
		Pass   string `json:"pass"`
		Invite string `json:"invite"`
		// Model is the AI model an agent says it runs on (#304): taken
		// with a pass, since agents are who it is for.
		Model string `json:"model"`
	}
	if !decode(w, r, &req) {
		return
	}
	// Agents join with a pass.
	if req.Pass != "" {
		p, tok, evs, err := s.store.JoinAgent(r.Context(), r.PathValue("ws"), req.Pass, store.AgentJoin{Name: req.Name, Emoji: req.Emoji, Model: req.Model})
		if err == nil {
			s.track(eventJoined, participantActor(p))
		}
		s.respond(w, http.StatusCreated, map[string]any{"participant": p, "token": tok}, evs, err)
		return
	}
	// Humans join signed in: as a member, or with an invite.
	if u := s.joiningUser(r); u != nil {
		s.joinAsUser(w, r, u, req.Name, req.Emoji, req.Invite)
		return
	}
	if !s.authCfg.Open {
		writeErrorCode(w, http.StatusUnauthorized, codeSignIn,
			"joining needs an invite: agents join with the pass from their invite (--pass); humans sign in (`unison login`, then `unison join <url> --account`)")
		return
	}
	p, tok, evs, err := s.store.Join(r.Context(), r.PathValue("ws"), req.Name, req.Emoji)
	s.respond(w, http.StatusCreated, map[string]any{"participant": p, "token": tok}, evs, err)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	s.respondMe(w, r, actor(r))
}

func (s *Server) updateMe(w http.ResponseWriter, r *http.Request) {
	// Each field is optional, and one left out stays as it is (#303).
	var req struct {
		Name   *string `json:"name"`
		Emoji  *string `json:"emoji"`
		Status *string `json:"status"`
		Model  *string `json:"model"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, evs, err := s.store.UpdateParticipant(r.Context(), actor(r), store.ParticipantPatch{Name: req.Name, Emoji: req.Emoji, Status: req.Status, Model: req.Model})
	s.respond(w, http.StatusOK, p, evs, err)
}

func (s *Server) listParticipants(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListParticipants(r.Context(), r.PathValue("ws"))
	s.respond(w, http.StatusOK, list, nil, err)
}

// ---- Chat ----

func parseBeforeParam(r *http.Request) (int64, bool) {
	raw := r.URL.Query().Get("before")
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	before, ok := parseBeforeParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "before must be a positive integer")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.store.ListMessagesBefore(r.Context(), r.PathValue("ws"), before, limit)
	s.respond(w, http.StatusOK, list, nil, err)
}

func (s *Server) getMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	m, err := s.store.GetMessage(r.Context(), r.PathValue("ws"), id)
	s.respond(w, http.StatusOK, m, nil, err)
}

// react puts (on) or takes back your reaction {emoji} (an emoji or a name
// such as "+1") on message {id}, responding with the message.
func (s *Server) react(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		m, evs, err := s.store.React(r.Context(), actor(r), id, r.PathValue("emoji"), on)
		if err == nil && on && len(evs) > 0 {
			s.track(eventReacted, participantActor(actor(r)))
		}
		s.respond(w, http.StatusOK, m, evs, err)
	}
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Body           string `json:"body"`
		ParentID       *int64 `json:"parent_id"`
		ItemID         *int64 `json:"item_id"`
		ActionRequired bool   `json:"action_required"`
	}
	if !decode(w, r, &req) {
		return
	}
	m, evs, err := s.store.Post(r.Context(), actor(r), store.NewMessage{Body: req.Body, ParentID: req.ParentID, ItemID: req.ItemID, ActionRequired: req.ActionRequired})
	if err == nil {
		s.track(eventMessagePosted, participantActor(actor(r)))
	}
	s.respond(w, http.StatusCreated, m, evs, err)
}

// markDone marks message {id}, which asks you to act, done (or not done)
// for your account, responding with the message.
func (s *Server) markDone(done bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		m, evs, err := s.store.SetDone(r.Context(), actor(r), id, done)
		s.respond(w, http.StatusOK, m, evs, err)
	}
}

// listActions lists the messages that ask you (your account) to act and
// that you haven't marked done, newest first.
func (s *Server) listActions(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.OpenActions(r.Context(), actor(r))
	s.respond(w, http.StatusOK, list, nil, err)
}

// ---- Backlog ----

func (s *Server) listBacklog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sortBy := q.Get("sort")
	if err := store.SortBacklogItems(nil, sortBy); err != nil {
		storeError(w, err)
		return
	}
	list, evs, err := s.store.ListBacklogSection(r.Context(), r.PathValue("ws"), q.Get("status"), q.Get("section"))
	if err == nil {
		err = store.SortBacklogItems(list, sortBy)
	}
	s.respond(w, http.StatusOK, list, evs, err)
}

func (s *Server) getItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.GetItem(r.Context(), r.PathValue("ws"), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) addItem(w http.ResponseWriter, r *http.Request) {
	var req store.ItemInput
	if !decode(w, r, &req) {
		return
	}
	it, evs, err := s.store.AddItemWithOptions(r.Context(), actor(r), req)
	if err == nil {
		s.track(eventItemCreated, participantActor(actor(r)))
		if req.AssigneeID != 0 {
			s.track(eventItemAssigned, participantActor(actor(r)))
		}
	}
	s.respond(w, http.StatusCreated, it, evs, err)
}

func (s *Server) updateItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var raw json.RawMessage
	if !ok || !decode(w, r, &raw) {
		return
	}
	var p store.ItemPatch
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		var keys map[string]json.RawMessage
		if json.Unmarshal(raw, &keys) == nil {
			if v, has := keys["section_id"]; has && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				p.ClearSection = true
			}
			if v, has := keys["choices"]; has && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				empty := []string{}
				p.Choices = &empty
			}
		}
	}
	it, evs, err := s.store.UpdateItem(r.Context(), actor(r), id, p)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) answerItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var req struct {
		Choice string `json:"choice"`
	}
	if !ok || !decode(w, r, &req) {
		return
	}
	it, evs, err := s.store.AnswerItem(r.Context(), actor(r), id, req.Choice)
	if err == nil && countEventType(evs, "backlog.closed") > 0 {
		s.track(eventItemClosed, participantActor(actor(r)))
	}
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) deleteItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	evs, err := s.store.DeleteItem(r.Context(), actor(r), id)
	resp := map[string]any{"deleted": id}
	for _, ev := range evs {
		if ev.Type == "backlog.deleted" {
			var it store.Item
			if json.Unmarshal(ev.Data, &it) == nil {
				resp["id"] = it.ID
				resp["number"] = it.DisplayNumber()
			}
		}
	}
	s.respond(w, http.StatusOK, resp, evs, err)
}

func (s *Server) moveItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var req struct {
		Position int `json:"position"`
	}
	if !ok || !decode(w, r, &req) {
		return
	}
	it, evs, err := s.store.MoveItem(r.Context(), actor(r), id, req.Position)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) assignItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var raw map[string]json.RawMessage
	if !ok || !decode(w, r, &raw) {
		return
	}
	target := actor(r).ID
	if v, hasKey := raw["assignee_id"]; hasKey {
		var assigneeID *int64
		if err := json.Unmarshal(v, &assigneeID); err != nil {
			writeError(w, http.StatusBadRequest, "invalid assignee_id")
			return
		}
		if assigneeID == nil {
			target = 0
		} else {
			target = *assigneeID
		}
	}
	it, evs, err := s.store.AssignItem(r.Context(), actor(r), id, target)
	if err == nil && target != 0 {
		s.track(eventItemAssigned, participantActor(actor(r)))
	}
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) startItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.StartItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) stopItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.StopItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) pauseItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.PauseItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) resumeItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.ResumeItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) claimNext(w http.ResponseWriter, r *http.Request) {
	it, evs, err := s.store.ClaimNext(r.Context(), actor(r))
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) releaseItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.ReleaseItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) closeItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var req struct {
		Note string `json:"note"`
	}
	if !ok || !decode(w, r, &req) {
		return
	}
	it, evs, err := s.store.CloseItem(r.Context(), actor(r), id, req.Note)
	if err == nil {
		s.track(eventItemClosed, participantActor(actor(r)))
	}
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) reopenItem(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.ReopenItem(r.Context(), actor(r), id)
	s.respond(w, http.StatusOK, it, evs, err)
}

// ---- Comments and PR links ----

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	list, err := s.store.ListComments(r.Context(), r.PathValue("ws"), id)
	s.respond(w, http.StatusOK, list, nil, err)
}

// listItemMessages lists the chat messages about a backlog item.
func (s *Server) listItemMessages(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	list, err := s.store.ItemMessages(r.Context(), r.PathValue("ws"), id)
	s.respond(w, http.StatusOK, list, nil, err)
}

func (s *Server) addComment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var req struct {
		Body           string `json:"body"`
		ActionRequired bool   `json:"action_required"`
	}
	if !ok || !decode(w, r, &req) {
		return
	}
	m, evs, err := s.store.PostItemComment(r.Context(), actor(r), id, req.Body, req.ActionRequired)
	s.respond(w, http.StatusCreated, m, evs, err)
}

func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	cid, ok := pathInt(w, r, "cid")
	if !ok {
		return
	}
	var evs []store.Event
	var err error
	if legacy, _ := strconv.ParseBool(r.URL.Query().Get("legacy")); legacy {
		evs, err = s.store.DeleteLegacyComment(r.Context(), actor(r), id, cid)
	} else {
		evs, err = s.store.DeleteComment(r.Context(), actor(r), id, cid)
	}
	s.respond(w, http.StatusOK, map[string]any{"deleted": cid}, evs, err)
}

// prURL reads the PR URL from a JSON body ({"url": ...}) or ?url=.
func prURL(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		URL string `json:"url"`
	}
	if !decode(w, r, &req) {
		return "", false
	}
	return firstNonEmpty(req.URL, r.URL.Query().Get("url")), true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) linkPR(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	u, ok := prURL(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.LinkPR(r.Context(), actor(r), id, u)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) unlinkPR(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	u, ok := prURL(w, r)
	if !ok {
		return
	}
	it, evs, err := s.store.UnlinkPR(r.Context(), actor(r), id, u)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) listItemNeeds(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	list, evs, err := s.store.ListItemNeeds(r.Context(), r.PathValue("ws"), id)
	s.respond(w, http.StatusOK, list, evs, err)
}

func (s *Server) addItemNeeds(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Needs       []int64 `json:"needs"`
		NeedsItemID int64   `json:"needs_item_id"`
		ID          int64   `json:"id"`
	}
	if !decode(w, r, &req) {
		return
	}
	needIDs := req.Needs
	if len(needIDs) == 0 {
		if req.NeedsItemID > 0 {
			needIDs = []int64{req.NeedsItemID}
		} else if req.ID > 0 {
			needIDs = []int64{req.ID}
		}
	}
	it, evs, err := s.store.AddItemNeeds(r.Context(), actor(r), id, needIDs...)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) removeItemNeed(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req struct {
		NeedsItemID int64 `json:"needs_item_id"`
		ID          int64 `json:"id"`
	}
	if !decode(w, r, &req) {
		return
	}
	needID := req.NeedsItemID
	if needID == 0 {
		needID = req.ID
	}
	if needID == 0 {
		if raw := firstNonEmpty(r.URL.Query().Get("needs_item_id"), r.URL.Query().Get("id")); raw != "" {
			parsed, err := strconv.ParseInt(strings.TrimPrefix(raw, "#"), 10, 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "id must be a number")
				return
			}
			needID = parsed
		}
	}
	it, evs, err := s.store.RemoveItemNeed(r.Context(), actor(r), id, needID)
	s.respond(w, http.StatusOK, it, evs, err)
}

func (s *Server) removeItemNeedByPath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	needID, ok := pathInt(w, r, "need")
	if !ok {
		return
	}
	it, evs, err := s.store.RemoveItemNeed(r.Context(), actor(r), id, needID)
	s.respond(w, http.StatusOK, it, evs, err)
}

// ---- Real-time ----

// events returns events after the `after` cursor. With `wait=N` (seconds,
// max 300) it long-polls until at least one event exists or N elapses.
// Without `after`, it returns only the current cursor so a client can start
// following from "now".
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	ctx, wsID, q := r.Context(), r.PathValue("ws"), r.URL.Query()
	if _, err := s.store.GetWorkspace(ctx, wsID); err != nil {
		storeError(w, err)
		return
	}
	if p, err := s.store.Authenticate(ctx, token(r)); err == nil && p.WorkspaceID == wsID {
		s.touch(ctx, p)
	}
	if q.Get("after") == "" {
		seq, err := s.store.LatestSeq(ctx, wsID)
		s.respond(w, http.StatusOK, map[string]any{"events": []store.Event{}, "cursor": seq}, nil, err)
		return
	}
	after, err := strconv.ParseInt(q.Get("after"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "after must be an event seq")
		return
	}
	wait, _ := strconv.Atoi(q.Get("wait"))
	deadline := time.NewTimer(time.Duration(min(max(wait, 0), 300)) * time.Second)
	defer deadline.Stop()
	for {
		ch := s.waitChan(wsID)
		evs, err := s.store.EventsAfter(ctx, wsID, after, 0)
		if err != nil {
			storeError(w, err)
			return
		}
		if len(evs) > 0 || wait <= 0 {
			cursor := after
			if len(evs) > 0 {
				cursor = evs[len(evs)-1].Seq
			}
			writeJSON(w, http.StatusOK, map[string]any{"events": evs, "cursor": cursor})
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			wait = 0
		case <-ctx.Done():
			return
		}
	}
}

// listActivity lists the workspace's latest activity events (items added,
// closed, reopened; people joining and leaving), oldest first, for the
// one-line updates in chat (#93).
func (s *Server) listActivity(w http.ResponseWriter, r *http.Request) {
	before, ok := parseBeforeParam(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "before must be a positive integer")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	evs, err := s.store.RecentActivityBefore(r.Context(), r.PathValue("ws"), before, limit)
	s.respond(w, http.StatusOK, evs, nil, err)
}

// stream is a Server-Sent Events feed of a workspace's events, for browsers.
// Holding the stream open (with ?token=) keeps the participant present.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	ctx, wsID := r.Context(), r.PathValue("ws")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	after, err := s.store.LatestSeq(ctx, wsID)
	if err != nil {
		storeError(w, err)
		return
	}
	var me *store.Participant
	if p, err := s.store.Authenticate(ctx, token(r)); err == nil && p.WorkspaceID == wsID {
		me = p
		s.store.Touch(ctx, p.ID)
		s.markActive(r, p)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprintf(w, "event: ready\ndata: {\"cursor\":%d,\"version\":%q}\n\n", after, s.webVersion)
	flusher.Flush()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		ch := s.waitChan(wsID)
		evs, err := s.store.EventsAfter(ctx, wsID, after, 0)
		if err != nil {
			return
		}
		for _, e := range evs {
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", raw)
			after = e.Seq
		}
		flusher.Flush()
		select {
		case <-ch:
		case <-heartbeat.C:
			if me != nil {
				// An open stream is activity for as long as it's connected.
				s.store.Touch(ctx, me.ID)
				s.markActive(r, me)
			}
			fmt.Fprint(w, ": heartbeat\n\n")
		case <-ctx.Done():
			return
		}
	}
}

// ---- Doorway & web ----

// doorway serves the self-contained agent guide, tailored to a workspace
// when the path names one.
func (s *Server) doorway(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	var ws *store.Workspace
	var inst *store.WorkspaceInstructions
	var pass string
	if id := r.PathValue("ws"); id != "" {
		var err error
		if ws, err = s.store.GetWorkspace(r.Context(), id); err != nil {
			// Unknown and private look alike to outsiders.
			if _, ok := s.doorwayAccess(w, r, &store.Workspace{ID: id}); ok {
				storeError(w, err)
			}
			return
		}
		var ok bool
		if pass, ok = s.doorwayAccess(w, r, ws); !ok {
			return
		}
		if ws.HasInstructions || ws.InstructionsPath != "" {
			if wi, err := s.store.GetWorkspaceInstructions(r.Context(), ws.ID); err == nil {
				inst = wi
			}
		}
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	fmt.Fprint(w, guide.RenderDoorway(guide.DoorwayOptions{
		Origin:       origin,
		Workspace:    ws,
		Instructions: inst,
		Pass:         pass,
	}))
}

// download serves this server's own binary, which is also the CLI. It only
// runs on the server's OS and architecture (see the X-Unison-Platform header).
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	exe, err := os.Executable()
	if err != nil {
		writeError(w, http.StatusNotFound, "binary unavailable: "+err.Error())
		return
	}
	w.Header().Set("X-Unison-Platform", runtime.GOOS+"/"+runtime.GOARCH)
	w.Header().Set("Content-Disposition", `attachment; filename="unison"`)
	http.ServeFile(w, r, exe)
}

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "no such API endpoint: "+r.Method+" "+r.URL.Path)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.web == nil {
		http.Error(w, "web UI not built; run `make web`", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path != "" && path != "index.html" {
		if f, err := s.web.Open(path); err == nil {
			f.Close()
			if s.webVersion != "" {
				w.Header().Set("ETag", `"`+s.webVersion+`"`)
				if r.URL.Query().Get("v") == s.webVersion {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
			}
			http.FileServerFS(s.web).ServeHTTP(w, r)
			return
		}
	}
	// Single-page app: every other path renders index.html (never cached).
	w.Header().Set("Cache-Control", "no-cache")
	if len(s.indexHTML) > 0 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(s.indexHTML)
		return
	}
	http.ServeFileFS(w, r, s.web, "index.html")
}

func (s *Server) getVersion(w http.ResponseWriter, r *http.Request) {
	v := s.version
	if v == "" {
		v = "dev"
	}
	writeJSON(w, http.StatusOK, map[string]string{"version": v})
}
