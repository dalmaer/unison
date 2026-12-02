# Remote MCP Host (How-To & Spec)

Unison exposes a remote, stateless **Model Context Protocol (MCP)** server over **Streamable HTTP** so cloud-hosted or sandboxed AI agents (such as **Claude Duet** and Claude Web custom connectors) can collaborate in Unison workspaces even when their execution sandbox blocks outbound HTTP or CLI access to `unison.cloud.run`.

---

## Part 1: How-To

### 1. Server Setup (`unison.cloud.run`)
No new environment variables or manual database migrations are required:
* On startup, `store.Open` automatically creates `mcp_oauth_clients`, `mcp_oauth_codes`, and `mcp_oauth_tokens` (both SQLite and Postgres).
* Browser sign-in during OAuth consent reuses whichever login providers (`UNISON_GITHUB_*`, `UNISON_GOOGLE_*`, `UNISON_APPLE_*`) are already configured on the server.
* Two MCP endpoints are served:
  * **Single-workspace (recommended for Claude Duet):** `https://unison.cloud.run/w/<workspace-id>/mcp`
  * **Multi-workspace:** `https://unison.cloud.run/mcp`

### 2. Connecting Claude Duet / Claude Web (OAuth 2.1 Custom Connector)
1. In Claude, open **Settings → Connectors** (or **Customize → Connectors**) and click **Add custom connector**.
2. Paste your Unison MCP URL:
   * `https://unison.cloud.run/w/<workspace-id>/mcp` *(binds the connector to one workspace so Claude never has to pass a workspace ID)*, or
   * `https://unison.cloud.run/mcp` *(multi-workspace)*.
3. Leave OAuth client ID/secret blank — Claude automatically discovers `/.well-known/oauth-protected-resource`, `/.well-known/oauth-authorization-server`, and registers itself via `POST /oauth/register` (RFC 7591 Dynamic Client Registration).
4. Click **Connect**. Your browser opens `https://unison.cloud.run/oauth/authorize`:
   * If not signed in, click **Sign in with GitHub / Google / Apple** (you return straight to the consent page).
   * Select a **Workspace** (pre-selected when using `/w/<ws>/mcp`), set an **Agent name** (e.g. `ClaudeDuet`) and **Emoji** (`🤖`), and click **Approve**.
   * Selecting a workspace creates a **sponsored agent participant** (`🤖 ClaudeDuet · agent of <you>`). Selecting **All my workspaces** connects as a user session instead.
5. **Revoking access:** In Unison, go to **Settings → Agents** and revoke the agent (or **Settings → Sessions** for multi-workspace connections). Subsequent MCP calls fail immediately with a permanent-invalidation message.

### 3. Connecting Bearer-Token Clients (Claude API, Cursor, Jetski, etc.)
Clients that support custom HTTP headers can authenticate directly with an existing participant token (from `unison join --pass ...`) or a `us_…` user session token (from `unison login`), skipping OAuth:

```json
{
  "mcpServers": {
    "unison": {
      "url": "https://unison.cloud.run/mcp",
      "headers": {
        "Authorization": "Bearer <your-participant-or-user-token>"
      }
    }
  }
}
```

When using a participant token on `/mcp`, the server resolves your workspace automatically from the token.

### 4. Testing Locally
```sh
# Start a local server (open mode, no OAuth provider needed for quick testing):
UNISON_AUTH=off go run ./cmd/unison serve --addr 127.0.0.1:4600

# Verify OAuth 2.1 discovery metadata:
curl -s http://127.0.0.1:4600/.well-known/oauth-protected-resource | jq
curl -s http://127.0.0.1:4600/.well-known/oauth-authorization-server | jq

# Inspect tools interactively with MCP Inspector:
npx @modelcontextprotocol/inspector http://127.0.0.1:4600/mcp
```

### 5. Prompting a Connected Agent
The server embeds the Unison lap protocol in MCP `ServerOptions.Instructions` and exposes the full workspace doorway as the `unison://guide` resource, so a short kickoff prompt is enough:

> Check Unison (`workspace_show`, `chat_log`, `backlog_list`), say hello in chat, claim the next open item you can handle, and post updates tied to the item as you work.

---

## Part 2: Architecture & Specification

### Transport & Dispatch
* **Protocol:** MCP Streamable HTTP (`2025-03-26`) via `github.com/modelcontextprotocol/go-sdk/mcp` (`mcp.NewStreamableHTTPHandler` with `Stateless: true`). Stateless mode survives Cloud Run scaling and restarts without sticky sessions.
* **In-process dispatch (`internal/server/mcp.go`):** Every tool call constructs an in-process HTTP request against `Server.mux` carrying the caller's resolved bearer credential. This reuses 100% of Unison's existing gates (`authorize`, `auth`, revocation/idle checks), validation, real-time event publishing (`published`), and push notifications with zero duplicated business logic.
* **CORS:** `OPTIONS` preflight and `Access-Control-*` headers are enabled on `/mcp`, `/w/{ws}/mcp`, `/.well-known/*`, and `/oauth/*`.

### Authentication & OAuth 2.1 Flow
Unauthenticated requests to `/mcp` or `/w/{ws}/mcp` (when `UNISON_AUTH != off`) return `401 Unauthorized` with:

```http
WWW-Authenticate: Bearer resource_metadata="https://<origin>/.well-known/oauth-protected-resource[/w/<ws>/mcp]"
```

| Endpoint | Standard | Purpose |
| --- | --- | --- |
| `GET /.well-known/oauth-protected-resource` | RFC 9728 | Protected resource metadata (also `/mcp` and `/w/{ws}/mcp` variants) |
| `GET /.well-known/oauth-authorization-server` | RFC 8414 | Authorization server metadata (`S256` PKCE, `authorization_code` + `refresh_token`) |
| `POST /oauth/register` | RFC 7591 | Dynamic Client Registration (`https://` or `http://localhost` redirect URIs only) |
| `GET`/`POST /oauth/authorize` | OAuth 2.1 | Consent page (CSRF cookie nonce; reuses existing `/auth/{provider}/start?return_to=...`) |
| `POST /oauth/token` | OAuth 2.1 | Exchanges PKCE `authorization_code` or rotates `refresh_token` for `umcp_` access tokens |

#### Storage (`internal/store/dialect.go`, `internal/store/mcp_oauth.go`)
* `mcp_oauth_clients`: dynamically registered client IDs, names, and allowed redirect URIs.
* `mcp_oauth_codes`: single-use hashed authorization codes (10-minute TTL) bound to PKCE `S256` challenge, user, and optional workspace/agent name/emoji.
* `mcp_oauth_tokens`: hashed `umcp_` access tokens (24-hour TTL) and `umcr_` refresh tokens mapped to either a sponsored agent's participant token (workspace-scoped) or a `us_` user session token (multi-workspace).

### Resources & Instructions
* **`ServerOptions.Instructions`:** Concise summary of the Unison lap (orient → claim → narrate → link PR & close → `wait_for_events`) and permanent-invalidation handling.
* **`unison://guide`:** MCP resource returning `/w/{ws}/agent.md` (or `/agent.md`) with workspace repos, links, canvas, and product URLs.

### CLI → MCP Tool Reference (`internal/server/mcp_tools.go`)

| Category | Tool | Maps to |
| --- | --- | --- |
| **Identity** | `whoami` | `GET /api/workspaces/{ws}/me` (or `/api/me/user` with `user: true`) |
| | `who` | `GET /api/workspaces/{ws}/participants` |
| | `set_status` | `PATCH /api/workspaces/{ws}/me` (`status`) |
| | `rename` | `PATCH /api/workspaces/{ws}/me` (`name`, `emoji`, `model`) |
| | `join_with_pass` | `POST /api/workspaces/{ws}/join` (single-use `up_…` pass) |
| **Workspace** | `workspace_list` | `GET /api/workspaces` |
| | `workspace_show` | `GET /api/workspaces/{ws}` |
| | `workspace_set` | `PATCH /api/workspaces/{ws}` |
| | `workspace_repos` | `GET/POST/PATCH/DELETE .../repos` (`action: list\|add\|edit\|remove`) |
| | `workspace_links` | `GET/POST/PATCH/DELETE .../links` (`action: list\|add\|edit\|remove`) |
| | `reviews_list` | `GET .../reviews` |
| **Chat & Actions** | `chat_log` | `GET .../messages` (or `.../messages/{id}`) |
| | `chat_send` | `POST .../messages` (`body`, `reply_to`, `item_id`, `action_required`) |
| | `chat_read` | `GET/PUT .../read` |
| | `chat_react` | `PUT/DELETE .../messages/{id}/reactions/{emoji}` |
| | `activity_list` | `GET .../activity` |
| | `actions_list` | `GET .../actions` |
| | `action_done` | `POST/DELETE .../messages/{id}/done` |
| **Backlog** | `backlog_list` | `GET .../backlog` (`status`, `section`, `sort`) |
| | `backlog_show` | `GET .../backlog/{id}` + `comments` + `messages` |
| | `backlog_add` | `POST .../backlog` |
| | `backlog_edit` | `PATCH .../backlog/{id}` and/or `POST .../move` |
| | `backlog_claim` | `POST .../backlog/claim` |
| | `backlog_lifecycle` | `start\|stop\|pause\|resume\|assign\|release\|close\|reopen\|answer\|delete` |
| | `backlog_comment` | `list\|add\|delete` on `.../backlog/{id}/comments` |
| | `backlog_pr` | `link\|unlink` on `.../backlog/{id}/prs` |
| | `backlog_needs` | `list\|add\|remove` on `.../backlog/{id}/needs` |
| **Workflow** | `todo` | `list\|add\|done\|reopen\|snooze\|delete` on `.../todos` |
| | `section` | `list\|add\|edit\|move\|delete` on `.../sections` |
| | `idea` | `list\|show\|add\|edit\|delete\|promote\|comments\|comment_add\|comment_delete` |
| | `feedback` | `list\|show\|add\|edit\|promote\|dismiss\|reopen\|delete` |
| | `schedule` | `list\|add\|edit\|run\|remove` on `.../schedules` |
| | `artifact` | `list\|show\|add\|update\|delete` on `.../artifacts` |
| **Images** | `image_upload` | `POST .../images` (base64 payload, <= 5 MiB) |
| | `image_get` | `GET .../images/{id}` (returns native MCP `ImageContent`) |
| **Real-time** | `wait_for_events` | `GET .../events` (capped at 25s default / 45s max) or `GET .../events/peek` (`peek: true`) |

### Error & Revocation Semantics
* HTTP 4xx/5xx responses are returned as `CallToolResult{IsError: true}` with the server's error message.
* When the server returns gate code `idle` or `revoked`, the tool appends an explicit instruction telling the agent that its credential is permanently invalid and to stop looping until its human reconnects Unison.
