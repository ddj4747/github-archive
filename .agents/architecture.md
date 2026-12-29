# Architecture and code map

## Processes and data flow

1. `cmd/github-archive/main.go` loads and validates the config, reads the
   token from its named environment variable, opens SQLite, and starts
   `internal/poll.Run`. It notices valid config edits and reloads the schedule.
   It records a worker heartbeat and handles interrupt and SIGTERM.
2. `internal/poll/loop.go` schedules targets in tiers. Selected (not
   `auto_added`) users and explicit repositories poll at their interval
   (default `model.DefaultPollInterval`), and ref-moving events in their
   feeds queue the named tracked repository. Auto-added users, their discovery,
   and their repositories share one evenly paced rotation whose period follows
   the target count and measured repository poll time (`friendPeriod`, at
   least one hour, no upper cap). Every few seconds the scheduler publishes
   its plan, the jobs running now, and the last hour of finished checks to
   `poll_cursors` under `store.ScheduleFeed`.
   Feeds and discovery pages run serially on the scheduler; up to
   `repoWorkers` repository polls run concurrently, never two for the same
   repository. GitHub's poll interval and backoff can change effective timing.
   Discovery persists its scan cursor, queue, and poll times. The worker can
   miss a ref that moves and returns between polls.
3. Repository polls read the Events API and fetch Git refs. Git and event
   success can be saved independently if the other side fails. Only
   committed event inserts can advance the event cursor. Save the ref
   snapshot after the corresponding database transaction commits.
4. `cmd/github-archive-panel/main.go` starts a separate HTTP service against
   the same SQLite archive and mirror directories. It serves embedded assets
   from `internal/panel/web`. Separate single-connection handles isolate analytics, payload searches and streaming exports from navigation. The browser refreshes the local archive roughly
   every 10 seconds; this is independent of the collector schedule.

## Ownership by package

| Area | Start here | What to keep intact |
| --- | --- | --- |
| Target model and config | `internal/model/{target,history}.go`, `internal/config/config.go`, `config.example.yaml` | Strict YAML keys, validated path segments, case-insensitive deduplication, explicit intervals, absolute resolved data root. `Load` requires the configured environment variable; `LoadForEditing` lets the panel validate settings without reading the secret. |
| GitHub requests | `internal/github/client.go`, `event_fetch.go`, `event.go`, `{repo,user,authenticated_user,discovery,search}.go` | HTTP and JSON parsing stay in this package. Pin the API origin, cap response bodies at 2 MiB and event pages at 10, stop at the saved cursor, and avoid logging secrets. An ETag is safe to reuse only for its persisted cursor. Honor GitHub polling and rate-limit headers without blocking unrelated targets. |
| Collector | `internal/poll/{loop,schedule,repo,user,authenticated_user,discovery}.go` | Cancellation, error and panic isolation, serial feeds with a small bounded repository worker pool, selected-before-friend tiers, bounded waits, transactional cursor advancement, and per-target logs. |
| Credential scanner | `internal/secretscan/`, `internal/store/{credentials,credential_storage,credential_rescan}.go` | Two collector-owned workers use Betterleaks 1.10.1 built-in rules over retained commit changes, not repeated whole-tree custom regex scans. Docker pins the image digest; host uses the same verified version via PATH or BETTERLEAKS_BIN. Explicitly disable validation and unsafe config loading. Never silently fall back. Isolate Git configuration and ignore archived scan exclusions. Bound and reap children/reports, keep raw values out of logs. Queue/findings/markers live in `credentials.sqlite`; main retains repository outbox and durable rescan intent. |
| Credential precision | `internal/credentialrules/`, `internal/store/credential_reviews.go` | Legacy rules only reclassify legacy findings. Betterleaks and historical Gitleaks rule decisions bypass them. Preserve raw findings, including superseded scan epochs; hide old epochs by default and expose them with fixed `superseded_scan` reasons. A full rescan or engine-policy change fences all pre-request workers. Review annotations/watermarks are derived and resumable; never log input values. |
| Commit identities | `internal/commitindex/`, `internal/store/commit_users*.go`, `internal/panel/commit_users.go` | Independent collector-owned background queue/backfill indexes retained commit author/committer fields and archived push attribution in `archive.sqlite`. Keep Git identity claims separate from GitHub event pushers. No inference of email ownership, no remote enrichment, no dependency on credential scan markers. Preserve aliases, emails, repository provenance, roles, dates, and idempotent retry behavior. |
| Archive schema and store | `internal/store/{schema,panel_schema,store}.go` | Panel indexes and trigger-maintained summaries are installed by `panel_schema.go`. Archive schema changes are additive and idempotent; the credential relocation explicitly moves legacy tables using copy/commit/verify/drop. Use WAL, a busy timeout, and one SQLite connection per handle. Call `sqlite.StrictPragmas(true)` immediately before opening each database handle. Use a plain filename or one SQL statement per `_pragma` parameter. |
| Git history | `internal/mirror/{remote,fetch,refs,recovery}.go` | Use system Git with explicit heads/tags refspecs and no pruning. Compare against the remote snapshot, since stale local refs are intentionally retained. Pin replaced/deleted old tips, check objects locally, and preserve Git config backups during conservative mirror recovery. |
| Panel and auth | `internal/panel/panel.go`, `cmd/github-archive-panel/main.go` | Register routes here. Keep local host, peer address, and write origin checks. Docker bridge mode is explicit. The trusted origin is an exact HTTPS origin behind Caddy. Target edits validate and replace the config atomically. |
| Lists, filters, exports | `internal/panel/{query,filters,targets,activity_dates,recent_refs,ref_tip_dates}.go` | Query the archived data and paginate. Use the same filters and sort for lists and exports. An actual observation, matching push, and tip commit time are distinct timestamp sources. |
| Historical state and downloads | `internal/panel/{state,history,history_changes,tree,commit_bundle}.go`, full repo bundle in `query.go` | Resolve exact saved commits, validate repository paths and object IDs, and read only retained local Git history. Bound views and stream downloads. |
| Panel search, logs, UI | `internal/panel/{search,logs}.go`, `internal/panel/web/{index.html,app.js,statistics.js,style.css,icons.svg,fonts/}` | GitHub user search uses a public client, bounded cache, shared request/rate-limit handling, typing debounce, and GitHub-hosted avatars. Render untrusted data as text. Preserve focus and avoid replacing views with stale responses. The CSP allows only embedded assets, so fonts and icons ship with the panel and inline style attributes do not work. Red marks errors and rewritten or deleted history; nothing else uses it. |

## Archive contract

Both SQLite files and their sidecars live under the resolved database root, which defaults to the data root. Mirrors, snapshots and logs always use the data root.

- `archive.sqlite` is the primary database. `activity_events` uses
  `(scope,event_id)`, so one event can appear once per feed scope.
  `ref_changes` uses `(owner,name,ref_name,old_sha,new_sha)`. Keep the five
  identity columns when adding metadata. `ref_observations` records new ref
  observation times and `ref_tip_dates` caches dates derived from local Git
  objects for historical rows. Derived times must never masquerade as actual
  observations.
- `credentials.sqlite` holds credential findings, completed scan markers,
  queue state, precision reviews, and scanner migration metadata. The archive
  retains only a repository/generation notification outbox for transactional
  event delivery. Existing legacy credential tables are copied and committed
  into the scanner database before their main-archive tables are removed.
  Migration is idempotent; do not rely on attached WAL databases being
  crash-atomic. Removing only the scanner database while both services are
  stopped must requeue known repositories without changing archive cursors.
- Repo event scope/feed: `repo:owner/name` / `repo-events:owner/name`. User
  event scope/feed: `user:login` / `user-events:login`. The authenticated
  user feed has a separate cursor. Ref feed: `refs:owner/name`. Preserve the
  existing keys so upgrades continue from saved cursors.
- `repos/<owner>/<name>/mirror.git` stores a bare Git repository.
  `repos/<owner>/<name>/ref-snapshot` represents the last saved remote
  heads and tags. `refs/keep/<sha>` pins old tips. The same repository
  directory holds `archive.log`; user logs live at
  `users/<login>/archive.log`. Logs rotate at 1 MiB with two old segments.
- Public user polls use the public events endpoint. The optional
  authenticated fetcher requires the token to authenticate as that user.
  Repository discovery watches repositories owned by a configured user;
  it does not turn contributions to arbitrary repositories into targets.
  Configured accessible private repos can have non-public repo events.

## UI and API entry points

- `/api/config`, `/api/targets`, `/api/stats`, and `/api/log` support
  management, filtering target lists, and worker diagnostics.
- `/api/statistics` (`internal/panel/statistics.go`) drives the Statistics
  tab: bucketed commits, events, and observed ref changes for `24h`, `7d`,
  `30d`, `90d`, `1y`, or `range=custom` with inclusive `from` and `to` dates,
  optionally for one `repository` (`owner` or `owner/name`). It also returns
  the preceding period, top lists, a local-time commit heatmap, rewrites in
  the period, and polling health. `/api/activity-calendar` returns daily
  counts for a year. Both read `activityIndex` (`activity_index.go`), one small
  in-memory record per commit, event, and ref change. It loads newest first
  after the first request and then reads only rows above its last rowid.
  Statistics responses are cached for 15 seconds. Ref counts exclude the
  creations recorded during a repository's first mirror.
- `/api/workers` (`internal/panel/workers.go`) drives the Workers tab from
  the published schedule plus the credential and commit-user queues. It is
  read-only and cached for a few seconds. The panel never starts those scans.
- `/api/events`, `/api/filter-options`, `/api/refs`, and
  `/api/recent-ref-changes` drive Activity and Ref History. Exports use
  `/api/export/events` and `/api/export/refs`. Dates entered in the browser
  are local calendar dates sent as an inclusive lower and exclusive upper
  instant. Undated refs are handled explicitly.
- `/api/credentials` lists local secret findings with repository and text
  filters, pagination, and scanner queue counts. The Credentials tab displays
  values and full source lines as text inside expandable findings; it never
  validates them remotely. Optional source-line context is saved in
  `credentials.sqlite` and must match the exact returned sample commit when
  grouping findings.
  `grouped=1` collapses identical locations across commits; `include_suppressed=1`
  exposes filtered candidates with fixed reason codes. Both options apply
  before pagination, and the per-commit response remains the API default.
- `POST /api/credentials/rescan` queues every known repository, ignoring list
  filters. Preserve origin/host checks; the panel does no scanning. Durable
  epoch changes invalidate scan-completion markers and stale worker writes
  without deleting archived raw findings, activity, or commit identities.
  Concurrent requests coalesce while a full rescan is active.
- `/api/credentials/source` returns a recorded finding's stored source line,
  or reads that exact line from its retained commit for older findings. Validate
  membership, commit, path and line; never put credential values in URLs. Bound
  reads, flag truncated lines, render source as text, and keep it out of logs.
- `/api/commit-users` powers the Commit users tab with search, identity-type
  filtering, and pagination before expanding each user's complete email list.
  Searches use `CommitUserIndex` (`internal/store/commit_user_search.go`), which
  keeps the distinct identities in memory and follows new rows by rowid. Terms
  are ANDed, `-` excludes, quotes keep a phrase, `*` and `?` are wildcards.
  `field` narrows a search to `email`, `name`, `login`, or `repository`.
- Both indexes rely on their source tables only gaining rows. Code that edits
  or deletes such rows must also reset the index. While one is loading, its
  endpoint answers 202 with `Retry-After` and a progress value.
  Pushers aggregate emails in commits they pushed, not emails proven to belong
  to them. Git identities are grouped independently by email, not display name.
  The panel only reads this index; the collector performs historical backfill.
- `/api/event-state` and `/api/ref-state` resolve historical commits from
  archived records. A repository can be opened even when an event does not
  identify a commit. Avoid guessing that the current tip was the state at
  the time of an event.
- `/api/repository/{history,tree,file,snapshot,commit-bundle,bundle}`
  back the bookmarkable per-repo panel and downloads. A commit bundle
  contains the chosen commit and ancestors; a full bundle includes local
  refs, including preservation pins. ZIP snapshots include tracked files;
  Git LFS content and submodule repositories are outside their scope.
