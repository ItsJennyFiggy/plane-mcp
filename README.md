# plane-mcp

[![Go Reference](https://pkg.go.dev/badge/github.com/ItsJennyFiggy/plane-mcp.svg)](https://pkg.go.dev/github.com/ItsJennyFiggy/plane-mcp)
[![Go Report Card](https://goreportcard.com/badge/github.com/ItsJennyFiggy/plane-mcp)](https://goreportcard.com/report/github.com/ItsJennyFiggy/plane-mcp)
[![CI](https://github.com/ItsJennyFiggy/plane-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/ItsJennyFiggy/plane-mcp/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ItsJennyFiggy/plane-mcp)](https://github.com/ItsJennyFiggy/plane-mcp/releases/latest)
[![Container](https://img.shields.io/badge/ghcr.io-plane--mcp-blue?logo=docker)](https://github.com/ItsJennyFiggy/plane-mcp/pkgs/container/plane-mcp)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A Go-native [Model Context Protocol](https://modelcontextprotocol.io) (MCP) server that wraps the [Plane.so](https://plane.so) REST API and exposes clean, token-efficient, name-resolved tools to AI agents over stdio or Streamable HTTP — for automated task tracking, progress reporting, and workspace planning.

## Table of Contents

- [Features](#features)
- [Installation](#installation)
- [Quickstart](#quickstart)
- [Configuration](#configuration)
- [Tool Scoping Profiles](#tool-scoping-profiles)
- [Tools Reference](#tools-reference)
- [Building from Source](#building-from-source)
- [Contributing](#contributing)
- [Security](#security)
- [License](#license)

## Features

- **Stdio transport (default)** — communicates over standard I/O to plug into Claude Desktop, Claude Code, or any MCP client.
- **Streamable HTTP transport (optional)** — run `plane-mcp` as a persistent network service (e.g. behind a gateway) by setting `--port`/`PORT`. Requires `MCP_CALLER_SECRET`; callers authenticate via `Authorization: Bearer <secret>` or `X-Caller-Secret`.
- **Tool scoping profiles** — restrict the exposed tool surface via `PLANE_MCP_PROFILE=worker|planner|reviewer|full`, or pin an exact allowlist with `PLANE_MCP_TOOLS`. Keeps worker agents away from destructive/planning tools and limits reviewers to read + comment-back.
- **Project administration (full profile)** — create projects, list project members, and add members with roles, all verified read-after-write, so agents can bootstrap new projects without manual Plane UI work.
- **Token-efficient serialization** — work items are serialized to compact YAML, UUID-valued fields (states, assignees, labels) are resolved to human-readable names, description HTML is converted to Markdown, and nulls are stripped to save LLM context.
- **Name resolution everywhere** — projects, states, labels, modules, and members can be referenced by name, identifier, email, or ID; the server resolves them to UUIDs for you.
- **Off-network ingress** — supports Cloudflare Access service tokens via headers to reach private/self-hosted Plane deployments.

## Installation

Choose whichever fits your setup. The server is a single self-contained binary.

### `go install`

Requires [Go 1.26+](https://go.dev/dl/). Installs the `plane-mcp` binary into `$(go env GOBIN)` (or `$GOPATH/bin`):

```bash
# Latest release
go install github.com/ItsJennyFiggy/plane-mcp/cmd/plane-mcp@latest

# Or pin a specific version
go install github.com/ItsJennyFiggy/plane-mcp/cmd/plane-mcp@v1.13.0
```

Make sure that directory is on your `PATH` so MCP clients can find `plane-mcp`.

### Prebuilt binaries

Download a prebuilt archive for your OS/arch (linux, macOS, Windows; amd64, arm64) from the [latest release](https://github.com/ItsJennyFiggy/plane-mcp/releases/latest), extract it, and place the `plane-mcp` binary on your `PATH`.

### Docker (GHCR)

Multi-arch images are published to the GitHub Container Registry:

```bash
docker pull ghcr.io/itsjennyfiggy/plane-mcp:latest
```

## Quickstart

`plane-mcp` is an MCP server: an MCP client launches it and talks to it over stdio. Add it to your client's configuration with the standard `mcpServers` block.

### Claude Desktop / Claude Code (binary on `PATH`)

```json
{
  "mcpServers": {
    "plane": {
      "command": "plane-mcp",
      "args": [],
      "env": {
        "PLANE_API_KEY": "your-plane-api-key",
        "PLANE_BASE_URL": "https://plane.example.com",
        "PLANE_WORKSPACE_SLUG": "your-workspace-slug",
        "PLANE_MCP_PROFILE": "full"
      }
    }
  }
}
```

### Docker variant

```json
{
  "mcpServers": {
    "plane": {
      "command": "docker",
      "args": [
        "run", "-i", "--rm",
        "-e", "PLANE_API_KEY",
        "-e", "PLANE_BASE_URL",
        "-e", "PLANE_WORKSPACE_SLUG",
        "-e", "PLANE_MCP_PROFILE",
        "ghcr.io/itsjennyfiggy/plane-mcp:latest"
      ],
      "env": {
        "PLANE_API_KEY": "your-plane-api-key",
        "PLANE_BASE_URL": "https://plane.example.com",
        "PLANE_WORKSPACE_SLUG": "your-workspace-slug",
        "PLANE_MCP_PROFILE": "full"
      }
    }
  }
}
```

The Claude Desktop config file lives at:

- **macOS:** `~/Library/Application Support/Claude/claude_desktop_config.json`
- **Windows:** `%APPDATA%\Claude\claude_desktop_config.json`

Claude Desktop has no official Linux build — on Linux, use Claude Code or another MCP client that reads the same `mcpServers` schema. After editing the config, restart your client and call the `ping` tool to verify the connection.

### Streamable HTTP variant

Run `plane-mcp` as a persistent network service instead of a per-client subprocess — useful behind a gateway (e.g. [agentgateway](https://agentgateway.dev)) shared by multiple agents/containers:

```bash
MCP_CALLER_SECRET=your-client-secret-here \
PLANE_API_KEY=your-plane-api-key \
PLANE_BASE_URL=https://plane.example.com \
PLANE_WORKSPACE_SLUG=your-workspace-slug \
plane-mcp --port 8085 --host 0.0.0.0
```

Then point an MCP client at it over HTTP:

```json
{
  "mcpServers": {
    "plane": {
      "type": "http",
      "url": "http://localhost:8085/",
      "headers": {
        "Authorization": "Bearer your-client-secret-here"
      }
    }
  }
}
```

*Note: `X-Caller-Secret` works the same as the `Authorization: Bearer` header. If `--port`/`PORT` is set without `MCP_CALLER_SECRET`, the server refuses to start rather than serve unauthenticated. Missing or invalid credentials return `401 Unauthorized` with `WWW-Authenticate: Bearer` (and unauthorized attempt logs are rate-limited to once per 10 seconds).*

**HTTP transport behavior & TLS requirement:**
- **TLS proxy required for non-loopback binds:** `--host 127.0.0.1` is the safe default. When binding `--host 0.0.0.0` (e.g., Docker or LAN access), `MCP_CALLER_SECRET` travels in plaintext over HTTP — always front non-loopback deployments with a TLS-terminating reverse proxy or private encrypted tunnel (such as a Cloudflare Tunnel / Gateway route).
- **Stateless Streamable HTTP & timeouts:** HTTP mode runs statelessly (`Stateless: true`) so container restarts never invalidate client sessions. `WriteTimeout` is disabled (`0`) to avoid cutting off long-lived SSE streams or bounded `429` retry chains.
- **Limits & healthcheck:** Request headers are capped at 16 KiB and request bodies at 4 MiB (`413` on oversized `Content-Length`). `GET /healthz` returns `200 ok` without authentication for container/load-balancer readiness checks.
- **Host allowlist (`MCP_ALLOWED_HOSTS`):** `host.docker.internal` and localhost/loopback hosts are accepted automatically. Set `MCP_ALLOWED_HOSTS` to a comma-separated list of additional exact hostnames or IPs (e.g. `192.168.86.32,plane-mcp`) when proxying through loopback or private IPs.

## Configuration

Most configuration is supplied via environment variables; transport is also controllable via flags.

| Variable | Flag | Required | Default | Description |
|---|---|:---:|---|---|
| `PLANE_API_KEY` | | ✅ | — | Personal Access Token for the Plane API. |
| `PLANE_BASE_URL` | | ✅ | — | Base URL of your Plane instance (e.g. `https://plane.example.com`, or your self-hosted URL). |
| `PLANE_WORKSPACE_SLUG` | | ✅ | — | The slug of the workspace to operate in. |
| `PLANE_MCP_PROFILE` | | | `full` | Tool scoping profile: `worker`, `planner`, `reviewer`, or `full`. See [Tool Scoping Profiles](#tool-scoping-profiles). |
| `PLANE_MCP_TOOLS` | | | — | Comma-separated explicit tool allowlist (e.g. `find_my_work,get_work_item`). When set, it **overrides** `PLANE_MCP_PROFILE` and only the listed tools are registered. |
| `CF_ACCESS_CLIENT_ID` | | | — | Cloudflare Access service-token client ID, for routing to private/tunneled Plane deployments. |
| `CF_ACCESS_CLIENT_SECRET` | | | — | Cloudflare Access service-token client secret. |
| `PORT` | `--port` | | — | Port to run the Streamable HTTP server on. If omitted, the server runs on stdio transport instead. |
| — | `--host` | | `127.0.0.1` | Host/IP to bind the HTTP server to. Use `0.0.0.0` to allow connections from Docker containers via `host.docker.internal`. |
| `MCP_CALLER_SECRET` | | ✅ (HTTP mode only) | — | Shared secret callers must present via `Authorization: Bearer <secret>` or `X-Caller-Secret` when running in HTTP mode. The server fails to start in HTTP mode if this is unset. Not used/required in stdio mode. |
| `MCP_ALLOWED_HOSTS` | | | — | Comma-separated allowlist of additional `Host` header hostnames/IPs accepted in HTTP mode alongside `localhost` and `host.docker.internal` (e.g. `192.168.86.32,plane-mcp`). |

## Downstream rate-limit retries

`plane-mcp` transparently recovers from bounded downstream Plane API HTTP `429 (Too Many Requests)` responses at the shared HTTP client boundary. When a Plane REST call returns `429`, the client retries within a fixed, zero-configuration policy before surfacing an error to the tool handler — so transient throttling by the Plane API does not become an LLM-visible failure or trigger repeated tool invocations.

The policy is:

- **Retries are limited to explicit `429` responses.** Transport errors and `5xx` responses are not retried — only a `429` tells the client to retry.
- **Bounded budget.** A single call makes at most 4 total requests (the initial attempt plus up to 3 retries).
- **`Retry-After` honored.** A valid `Retry-After` value — either delay-seconds (`120`) or an HTTP-date (`Wed, 21 Oct 2015 07:28:00 GMT`) — determines the next delay, capped at **5 seconds**.
- **Fallback backoff.** If `Retry-After` is missing or malformed, the client uses bounded exponential backoff (starting at 200ms, doubling per attempt, capped at 5s) with jitter to avoid thundering-herd retries.
- **Cancellation-aware.** Retry waits stop promptly when the request context is cancelled or reaches its deadline, and no further request is issued.
- **Replay-safe.** Request method, URL, headers, query parameters, and JSON body are replayed identically on each retry, including for mutating methods. Each discarded `429` response body is closed before the next attempt.
- **Budget exhaustion.** If all retries are exhausted, the original non-2xx error shape (including the final status and response body) is returned, so existing tool error behavior is unchanged.

These defaults are fixed and not configurable. Rate limits imposed by an upstream MCP gateway *before* a request reaches this process happen outside this repository's control and cannot be retried here.

## Tool Scoping Profiles

The active profile determines which tools are exposed to the agent. `planner` exposes the complete work-item tool set; `full` additionally exposes the project administration tools; `worker` and `reviewer` are deliberately restricted.

| Profile | Intended for | Surface |
|---|---|---|
| `worker` | Implementation agents | Read work items + report progress on their own tasks, plus Intake idea capture via `create_intake_work_item`. No cross-project listing/search, no CRUD, relations, or hierarchy tools. |
| `reviewer` | Review agents | Read-only access plus comment-back, plus Intake idea capture via `create_intake_work_item`. Can list/inspect items and comments, but cannot create, update, or transition canonical work. |
| `planner` | Planning agents | The complete work-item tool set, including create/update, assignees, relations, parent/child hierarchy, and cross-project moves. |
| `full` | Unrestricted | Every tool, including project administration (`create_project`, `list_project_members`, `add_project_members`). |

For finer control than a profile gives, set `PLANE_MCP_TOOLS` to an exact comma-separated list of tool names.

## Tools Reference

A `ping` tool is always registered (connection check), regardless of profile. The remaining tools are gated as follows.

### Read & query

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|:---:|:---:|:---:|:---:|
| `find_my_work` | List work items assigned to the current user, optionally filtered by project/state group. | ✅ | ✅ | ✅ | ✅ |
| `get_work_item` | Retrieve a single work item by identifier (e.g. `PROJ-123`). | ✅ | ✅ | ✅ | ✅ |
| `list_intake_work_items` | List a project's Intake queue with optional client-side status filtering and normal work-item visibility. | ✅ | ✅ | ✅ | ✅ |
| `get_intake_work_item` | Retrieve an Intake record by its project-prefixed underlying work-item identifier (e.g. `ASBX-10`). | ✅ | ✅ | ✅ | ✅ |
| `list_projects` | List all projects (identifier, name, id). | ✅ | ✅ | ✅ | ✅ |
| `list_project_labels` | List all labels in a project. | ✅ | ✅ | ✅ | ✅ |
| `list_modules` | List all modules in a project. | ✅ | ✅ | ✅ | ✅ |
| `list_states` | List all states in a project. | ✅ | ✅ | ✅ | ✅ |
| `list_work_items` | List work items in a project with optional filters. | | ✅ | ✅ | ✅ |
| `search_work_items` | Search work items across the workspace by text query. | | | ✅ | ✅ |
| `list_comments` | List all comments on a work item (HTML → Markdown). | | ✅ | ✅ | ✅ |
| `get_last_comment` | Get the most recently created comment on a work item. | | ✅ | ✅ | ✅ |
| `list_relations` | List all relations for a work item, grouped by type. | | | ✅ | ✅ |
| `list_children` | List a work item's child sub-issues. | | | ✅ | ✅ |

Intake discovery details:

* `list_intake_work_items` accepts the canonical statuses `pending`, `declined`, `snoozed`, `accepted`, and `duplicate`, or Plane's numeric values `-2` through `2`. Filtering is client-side because Plane ignores the Intake endpoint's `status` query parameter.
* Intake list visibility is annotated with one additional normal-work-item list request per project. Records absent from that response are returned with `visible_in_work_items: false`; a non-404 visibility API failure fails the tool response rather than returning an ambiguous result.
* `get_intake_work_item` resolves the project-prefixed identifier through the Intake list and then uses the underlying issue UUID for the detail route. A missing active-queue record or detail `404` includes guidance that an expired snooze or visibility change may be responsible.

### Intake submission & enrichment

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|:---:|:---:|:---:|:---:|
| `create_intake_work_item` | Submit a quick idea to a project's Intake queue; the issue is created directly in Triage with pending status and `IN_APP` source attribution. | ✅ | ✅ | ✅ | ✅ |
| `update_intake_work_item` | Enrich a pending Intake idea (`name`, `description`, `priority`) with mandatory read-after-write verification. | | | ✅ | ✅ |

Intake submission details:

* **Why Intake submission differs from `create_task`:** ideas land in Triage for human disposition instead of becoming canonical work items. Submission uses the dedicated Intake endpoint — `create_task` is deliberately not overloaded so the human-triage boundary stays visible in tool semantics.
* Creation returns the Intake record id, the underlying issue UUID, the resolved project-prefixed identifier (e.g. `ASBX-10`), and canonical pending status. If Plane's create response omits expanded issue data, the identifier is reconciled from a fresh Intake list read or the call fails loudly rather than guessing.
* Priority is validated client-side against `urgent|high|medium|low|none`, mirroring Plane's server-side validation, so bad values fail without an API round-trip.
* **Verified enrichment:** every requested field is re-read after the PATCH. Plane's Intake endpoint silently drops unsupported issue fields instead of rejecting them, so any field that fails verification is reported as a typed `enrichment_not_applied` error naming the ignored fields — updates are never claimed successful when they were not stored. An enrichment that unexpectedly changes the triage status is also rejected.
* **Pending-only boundary (capability limitation):** the record's current state is re-read before any decision, and disposed records (`accepted`, `declined`, `snoozed`, `duplicate`) are rejected — re-open them through the triage tools instead of enriching them. Plane provides no conditional-write primitive, so this gate cannot be atomic with the write: a concurrent triage transition between check and write is **detected and reported** by the mandatory post-write verification, not prevented.
* Every enrichment request issues an idempotent PATCH followed by read-after-write verification — no success path relies on pre-write reads alone.

**Deferred surfaces:** read-only Intake activity/history retrieval is deferred because no stable PAT API evidence exists for attributing submission and triage actions. Intake deletion is omitted entirely: its safety and verification contract could not be demonstrated against production data.

### Intake triage

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|:---:|:---:|:---:|:---:|
| `accept_intake_work_item` | Accept an Intake idea; moves the underlying work item out of Triage via the project default state. | | | ✅ | ✅ |
| `decline_intake_work_item` | Decline an Intake idea; optional reason is recorded as a comment on the underlying work item. | | | ✅ | ✅ |
| `snooze_intake_work_item` | Snooze an Intake idea until an RFC3339 deadline. | | | ✅ | ✅ |
| `mark_intake_duplicate` | Mark an Intake idea as a duplicate of an existing canonical work item; the target is never modified. | | | ✅ | ✅ |

Intake triage details:

* All four actions PATCH `/api/v1/workspaces/{slug}/projects/{pid}/intake-issues/{underlying_issue_uuid}/` — the only valid mutation route. Identifiers are resolved to underlying issue UUIDs internally.
* **Verified transitions:** Plane returns HTTP 200 even when it does not apply a change (e.g. insufficient project role). Every action re-reads the record after writing and fails with a typed `transition_not_applied` error listing likely causes — permission shortfalls for all actions, plus a missing project default state for acceptance. Results include canonical status, snooze deadline, duplicate target, resulting issue state, and normal-work-item visibility.
* Actions are idempotent: re-running one against a record already in the requested state reports `No change needed` without any writes — including decline-reason comments, which only post when an actual transition follows.
* `snooze_intake_work_item` requires a future RFC3339 timestamp. Past deadlines are rejected because Plane CE hides expired-snoozed records from both list and detail routes — such records would become unreachable through this API entirely.
* `mark_intake_duplicate` resolves the canonical target through the target identifier's own project prefix (e.g. `CORE-12` is looked up in project CORE), rejects self-duplicates and missing targets, and never modifies the target.

### Progress & comments

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|:---:|:---:|:---:|:---:|
| `add_comment` | Add a Markdown comment to a work item. | ✅ | ✅ | ✅ | ✅ |
| `report_progress` | Post a progress comment and optionally transition state. | ✅ | | ✅ | ✅ |
| `submit_for_review` | Attach a PR link, comment, and move the item to `In Review`. | ✅ | | ✅ | ✅ |

### Labels & assignees

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|---|:---:|:---:|:---:|
| `add_label_to_work_item` | Attach a label (by name or id) to a work item. | | | ✅ | ✅ |
| `remove_label_from_work_item` | Detach a label (by name or id) from a work item. | | | ✅ | ✅ |
| `assign_work_item` | Set / add / remove assignees by name, email, or id. | | | ✅ | ✅ |
| `create_project_label` | Create a label definition in a project. | | | ✅ | ✅ |
| `update_project_label` | Rename and/or recolor a label definition. | | | ✅ | ✅ |
| `delete_project_label` | Delete a label definition (requires `confirm:true`). | | | ✅ | ✅ |
| `provision_standard_labels` | Idempotently batch-create the standard label taxonomy in one project or all projects. `dry_run:true` previews without writing. | | | ✅ | ✅ |

### Create, update & hierarchy

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|:---:|:---:|:---:|:---:|
| `create_task` | Create a new work item (Markdown description, labels, assignees, module). | | | ✅ | ✅ |
| `update_work_item` | Update a work item's name, description, priority, state, or module. | | | ✅ | ✅ |
| `set_module` | Assign a work item to a module by name or ID. | | | ✅ | ✅ |
| `set_relation` | Create a relation between two work items. | | | ✅ | ✅ |
| `remove_relation` | ⚠️ Not functional — the Plane API exposes no relation-removal endpoint for API-key auth; remove relations via the Plane web UI. | | | ✅ | ✅ |
| `set_parent` | Set a work item's parent. | | | ✅ | ✅ |
| `clear_parent` | Remove a work item's parent reference. | | | ✅ | ✅ |
| `move_work_item` | Move a work item to another project (copies fields; optionally deletes the original). | | | ✅ | ✅ |

### Project administration

Project-scoped administration tools, gated to the `full` profile. The API key's owner needs workspace **admin** or **member** role to create projects; the creator automatically becomes project admin of the new project, so no separate invite step is needed.

| Tool | Description | `worker` | `reviewer` | `planner` | `full` |
|---|---|---|:---:|:---:|:---:|
| `create_project` | Create a project (name + unique identifier required; optional description, network `0`/`2`, emoji, project lead). Verified by re-resolving after creation. | | | | ✅ |
| `list_project_members` | List a project's members with their membership ids, emails, and project roles. | | | | ✅ |
| `add_project_members` | Add workspace members to a project or change their project role (upsert; roles `admin`/`member`/`guest`). Verified by re-listing after the write. | | | | ✅ |

Project administration details:

* **Bootstrap flow:** `create_project` → `add_project_members` → `provision_standard_labels` provisions a new project end-to-end without touching the Plane UI. The creator (the API key's owner) is automatically a project admin, and Plane bulk-creates the default states.
* **Role mirroring:** Plane rejects project roles that conflict with a member's workspace role — workspace admins can only join as project admins, workspace guests only as guests. `add_project_members` surfaces these rejections with guidance.
* **Verified writes:** both mutations re-read state after writing (`create_project` re-resolves the new project; `add_project_members` re-lists memberships) and fail loudly on mismatch rather than claiming success.
* **Scope boundary:** these tools administer projects the caller creates or is project admin of. Workspace-level actions (inviting new users to the workspace, changing workspace roles) are deliberately not exposed.

## Building from Source

Requires Go 1.26+.

```bash
git clone https://github.com/ItsJennyFiggy/plane-mcp.git
cd plane-mcp

# Install dependencies
go mod download

# Run the test suite (race detector + coverage)
go test -v -race -cover ./...

# Build the binary
go build -o plane-mcp ./cmd/plane-mcp

# Or run directly with your environment configured
PLANE_API_KEY=... PLANE_BASE_URL=... PLANE_WORKSPACE_SLUG=... go run ./cmd/plane-mcp
```

## Contributing

Contributions are welcome. If you are working in this repository (human or AI agent):

1. Review the rules in `.agents/rules/` before making changes — especially `.agents/rules/git_safety.md` (secrets prevention) and `.agents/rules/testing_standards.md` (TDD and coverage gates).
2. Develop on a feature branch and open a pull request; do not push directly to protected branches.
3. Ensure `go test -race -cover ./...` passes and coverage gates are met before requesting review.
4. Follow the branching and PR lifecycle described in `.agents/workflows/git-workflow.md`.

## Security

Never commit credentials. `PLANE_API_KEY` and Cloudflare Access secrets should be supplied via environment variables or your MCP client's `env` block, not checked into source.

If you discover a security vulnerability, please report it privately via [GitHub Security Advisories](https://github.com/ItsJennyFiggy/plane-mcp/security/advisories/new) rather than opening a public issue.

## License

Released under the [MIT License](LICENSE).
