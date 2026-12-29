# GitHub activity archive

GitHub Activity Archive saves GitHub events and Git history locally so you can
browse retained commits after a branch deletion or force-push.

- Track repositories and users, with optional discovery of repositories owned
  by the users you follow.
- Browse archived commits and files, compare ref changes, and download a ZIP
  snapshot or Git bundle.
- Filter and export events and ref changes as CSV or JSON.
- Scan retained history for potential credentials and browse findings by
  repository in the Credentials tab.

## Getting started

The quickest setup uses Docker Compose. Follow the [Docker setup guide](DOCKER.md)
to configure your targets and open the panel at
[`http://127.0.0.1:8765`](http://127.0.0.1:8765). The guide also covers an
authenticated HTTPS deployment on your own server and domain.

On Windows, double-click `StartDocker.bat` to pull the latest changes from the
configured GitHub branch, start Docker Desktop if needed, build and start both
services, and see the panel address. The pull is fast-forward-only; if the local
branch has diverged or has conflicting edits, the launcher stops and reports the
problem. To launch a project
in another folder, set `ARCHIVE_PROJECT_DIR` to that folder before launching,
for example in PowerShell: `$env:ARCHIVE_PROJECT_DIR = 'C:\path\to\project'`.
You can also pass the folder as an argument: `StartDocker.bat "C:\path\to\project"`.
The argument takes precedence; if neither is set, it uses the folder containing
the batch file. It creates
`archive-config/config.yaml` only when it is missing. Configure your targets
in that file or in the panel. A token is optional: set `GITHUB_TOKEN` in the
launching environment if you need private access or higher API limits. See
DOCKER.md for choosing a different host directory for the archive data.

### Separate the database and project history

Existing configurations keep everything in `data_root`. To put the databases
on an SSD and history on an HDD, use the [Docker storage settings](DOCKER.md#separate-drives)
or, for a host run, set both paths in the same YAML used by both programs.

```yaml
data_root: 'D:/GitHub Archive/history'
database_root: 'C:/GitHub Archive/database'
```

- `data_root` contains `repos/` and `users/`, including Git objects, snapshots and logs.
- `database_root` contains `archive.sqlite`, `credentials.sqlite` and their SQLite
  sidecars. Use local storage that supports SQLite WAL locking. Relative paths
  resolve from the working directory. The environment variable
  `ARCHIVE_DATABASE_ROOT` overrides the YAML when set.

**For an existing archive, stop both services before changing paths.** Back up
the archive. Copy both databases and any matching `-wal`, `-shm` and `-journal`
files together. Leave the history in place or copy the complete `repos/` and
`users/` directories to the new history location. Restart both programs and
check the paths under Targets, the totals, and an older snapshot. Keep the
backup until verified. Changing configuration does not move files.

The first startup builds indexes and exact counters from existing records.
Allow time and free space for the indexes and temporary WAL. Subsequent
updates happen within the collector's transactions. See [performance tests](PERFORMANCE.md)
for measured costs and reproduction steps.

### Run without Docker

The collector polls the repositories and users in a YAML configuration. It stores
events and ref changes in `archive.sqlite`, with a bare Git repository and a
rotating `archive.log` for each configured repository. User logs are stored
under their own directories. User monitoring reads public events by default.
You can also enable separate repository discovery and authenticated event
fetchers for individual users.

Copy `config.example.yaml` to `config.yaml` and edit the target lists and data
directory. For private repositories or higher API limits, optionally set the
environment variable named by `token_env` to a GitHub token with the required
access. Do not put the token in the YAML file. For example, in PowerShell:

```powershell
$env:PATH = 'C:\Program Files\Go\bin;' + $env:PATH
# Optionally set GITHUB_TOKEN in your environment before starting.
go run -mod=readonly ./cmd/github-archive -config config.yaml
```

On Windows, `powershell -NoProfile -ExecutionPolicy Bypass -File .\StartArchive.ps1`
is an alternative. It uses the `GITHUB_TOKEN` environment variable when set,
or a GitHub credential already saved by Git Credential Manager; otherwise it
uses unauthenticated public access. To save credentials, sign in first with
`git credential-manager github login`. The script passes the credential to the
archiver in its process environment and does not write it to the configuration.
If your configuration uses a different token environment variable, pass
`-TokenEnv` with that variable's name.

Git must also be on PATH. Press Ctrl+C to stop the process. Relative data
paths resolve from the working directory. The default polling interval is one
minute, and individual targets can override it; for example, set
`poll_interval: 30s` to check selected people more often. GitHub's event API
can ask for a longer interval, which the collector honors. Failures are written
to the target's log. Each target poll has a 30-minute deadline so a stalled Git
operation does not block the remaining targets indefinitely.

Targets are polled in tiers:

1. People you added yourself, and explicitly listed repositories, poll at
   their interval. When a selected person's feed shows a push, branch or tag
   creation, or deletion in a tracked repository, that repository is polled
   next. A new repository they own triggers an early discovery scan.
2. People added through friend scans (`auto_added`) and their repositories
   share one rotation. Its length is chosen automatically from how many there
   are and how long a repository check currently takes, with a one-hour
   minimum and no maximum; at about 3 seconds per check, 3,000 repositories
   take roughly 80 minutes, and slower checks lengthen it. The polls are
   spread evenly over that period instead of starting together. The
   Statistics tab shows the current rotation, and the Workers tab shows what
   the archiver is checking, scanning, and indexing.
3. Remaining capacity rescans the selected people's repositories, longest
   waiting first.

Event feeds and discovery pages run one at a time. Up to four repository polls
run at once, because most of their time is spent waiting on GitHub's Git
servers. A repository whose remote branches and tags still match the last
snapshot is not fetched again.

To automatically archive repositories owned by a user, set
`discover_repositories: true` for that user:

```yaml
users:
  - login: octocat
    discover_repositories: true
    authenticated_events: true
```

Discovery scans the user's public repositories and, when a token is available,
filters the repositories visible to the token by owner. The latter can include private repositories the
token is permitted to list. It does not discover repositories owned by other
accounts where the user merely contributed. Each discovered repository is
queued for the same event and Git mirror polling as an explicitly configured
repository, in the same tier as the user. Selected people's repository lists
are rescanned at most every 15 minutes. Discovery and its queue are saved
in SQLite, so scans and pending repositories continue after restart. Disabling
discovery stops automatic polling for that user but retains the existing
archive. An explicitly listed repository continues to be polled independently.
The token-visible listing is not available to every type of token; if it is
unavailable, the error is logged and public repository scans continue.

`authenticated_events: true` additionally polls GitHub's authenticated user
events endpoint with its own cursor. It can include private events only when
the token authenticates as that same user and has the required access (for
fine-grained tokens, Events user permission may be needed). Other users' events
remain public. Without a token, authenticated event polling is skipped. Both
settings are optional and default to false.

On the first poll, the mirror fetches the accessible heads and tags and the
events API supplies only its recent results, up to ten pages. Subsequent polls
continue from the saved cursors. Old rows and fetched Git objects remain after a
force-push or branch deletion; replaced and deleted tips are pinned under
`refs/keep/`. Changes that occur and disappear between polls, events outside
the API's available window, and data the token cannot access cannot be recovered.
The service polls GitHub's REST API and Git refs. Git ref changes appear
separately on Activity and are saved independently of the Events API. GitHub's
Events API can lag by 30 seconds to six hours and covers only supported event
types. Repository
listings can change while pages are being scanned; later scans retry discovery.
The archive can contain private repository data, so protect its directory and
back it up as appropriate.

## Development

On Windows, install Go 1.27.4 and put Git and Go on your PATH. Run
`go test -mod=readonly ./...`. The dependency lock test expects the standard
Go installation at `C:\Program Files\Go\bin\go.exe`. The tests use temporary
repositories and local HTTP test servers.

## Local management panel

Run the optional panel in a separate terminal, from the same working directory
as the archiver:

```powershell
$env:PATH = 'C:\Program Files\Go\bin;' + $env:PATH
go run -mod=readonly ./cmd/github-archive-panel -config config.yaml
```

Open `http://127.0.0.1:8765` in a browser. The panel listens only on a local
loopback address; keep it local because it provides access to the archive and
configuration. It does not need the token in its own environment. The running
archiver detects valid target changes and applies them automatically. Removing
a target or excluding a discovered repository stops its automatic polling and
retains the data already archived. Explicitly configured repositories are
polled independently of discovery exclusions.
The sidebar shows whether the archiver has recently checked in. Use “View log”
on a target to inspect errors when activity or mirrors are not appearing.

Use the panel to filter events and ref changes, export matching records as JSON
or CSV, and download a Git bundle for an existing mirror. CSV export prefixes
spreadsheet formula-like values for safety; JSON preserves exact values. A Git
bundle contains refs and the objects reachable from them. Ref history uses the
recorded observation time or a matching GitHub push. For older entries, the
panel can show the retained tip's commit date, which can predate the ref change.
Each row labels the source of its date.

In **Activity**, select an event type, user (the actor), or repository to filter
the recorded rows. The optional scope field accepts an exact feed scope such as
`repo:octocat/Hello-World` or `user:octocat`. The CSV and JSON exports use
the same filters. In **Targets**, type a GitHub username to see account
suggestions and avatars after a brief pause. Searches share a short cache and
pause when GitHub signals a rate limit. You can also enter a username manually.

Open an activity event to browse or download the commit recorded by a push
or completed pull request merge. Under **Ref history**, choose **Before** or
**After** to inspect a branch or tag change. For a deletion, **Before** opens
the last saved tip. A state is available when the record identifies a commit
that is retained in the mirror. Events such as stars do not identify one.

Choose **Browse files** to navigate folders and read text at the selected
commit. Larger text files and directory listings have paging controls.
A commit ZIP contains the tracked files at that commit. A commit bundle
contains the commit and its ancestors and can be opened with
`git clone snapshot-abc123.bundle restored` (use the downloaded filename).
Browsing and both downloads read from the local archive and use no GitHub API
quota.

The repository view also shows retained ref tips, including
`refs/keep/` pins for tips observed before a force-push or deletion. These
views can only show objects already fetched into the archive. Submodule contents
and Git LFS objects are separate and are not included in snapshots or bundles.

To restore a full downloaded Git bundle into a new working directory, use the
desired commit ID shown in the panel:

```sh
mkdir restored-repository
cd restored-repository
git init
git fetch ../archive.bundle 'refs/*:refs/archive/*'
git switch --detach COMMIT_ID
```

Replace `../archive.bundle` and `COMMIT_ID` with the actual bundle path and
commit ID. To restore just one snapshot, extract its ZIP and follow that
project's own installation instructions.

### Statistics

The **Statistics** tab counts commits, GitHub events, and branch or tag updates
for the last 24 hours, 7, 30, or 90 days, a year, or any dates you choose. Each total
is compared with the same length of time before it. Enter an owner or
`owner/repository` to limit everything on the page, apart from polling, to it.

Click a day or longer bar to open just that span. Commit authors and email
domains open the matching people in **Commit users**. **Export CSV** saves the
numbers behind the chart. The address keeps the period and filter, so a view can
be bookmarked. **Overview** shows the last year as a calendar; click a day to open
its statistics.

Commit counts use author dates in the indexed commits. Older periods can grow
as the archiver indexes more history. After the panel starts, it reads that
history once in the background, newest first, so the longer periods can take a
moment to appear.

### Commit users and email history

The **Commit users** tab lists GitHub pushers and Git author/committer identities
found in your archive. Expand a row to see its email list, recorded names,
author/committer roles, repositories, commit counts, and first/last dates.
Search by username, name, or email. **Match in** narrows the search to one of
those or switches it to repositories, and **Show** separates GitHub pushers from
Git identities. The buttons under the search box list the most common email
domains.

| Search | Finds |
| --- | --- |
| `anna` | Names, usernames, and emails containing "anna" |
| `anna kowalski` | People matching both words, in any order |
| `"anna kowalski"` | The exact phrase |
| `*@gmail.com` | Every address at gmail.com |
| `*@*.edu` | Every address ending in .edu |
| `j?n*` | `?` is exactly one character, `*` is any number |
| `*@gmail.com -bot` | Gmail addresses, without anyone matching "bot" |
| `owner/project` | People with commits in a matching repository |

A search with a wildcard has to match a whole email or username, or one whole
word of a name. Put a backslash before `*` or `?` to search for the character itself.
The first search after the panel starts reads the identity index once and shows
its progress.

Background workers backfill retained history and index new changes through a
durable queue. Completed commits are tracked independently from credential
scanning, so existing archives are indexed without resetting secret findings.
Identity metadata is retained in `archive.sqlite`; clearing `credentials.sqlite`
does not clear email history. The panel displays the index but does not run
indexing workers itself.

Git author/committer names and emails are unverified claims. A GitHub user can
push somebody else's commits: the emails listed for a **GitHub pusher** are
emails observed in commits they pushed, not proof that they own those addresses.
Git identities are grouped by exact email, not by display name; email spelling
and case variants remain visible. Name-only evidence is kept separately and may
represent unrelated people. Counts use distinct repository/commit pairs, so a
commit retained in two repositories counts twice. Dates come from commit
metadata or archived events, with evidence sources shown on each card. No
remote email validation or profile scraping is performed.

“Ever” means the history retained by this archive: local mirrors, preserved old
tips, and archived push events. Commits never captured locally or in an event
cannot be reconstructed. A missing mirror or unavailable object is retried
without erasing previously indexed identities.

### Credential scanning

The collector runs two background Betterleaks workers independently of its
polling loop. [Betterleaks is the original Gitleaks author's successor](https://www.aikido.dev/blog/betterleaks-gitleaks-successor),
with updated provider rules and token-efficiency filters. Docker includes
stable Betterleaks 1.10.1, pinned by image digest. Host runs use the same verified
version on `PATH`, or an absolute executable path in `BETTERLEAKS_BIN`.
For Windows:

```powershell
winget install --id Betterleaks.Betterleaks --exact --version 1.10.1
# Restart your terminal after installation, then check:
betterleaks version
```

The scanner does not silently fall back to Gitleaks or the old detector if Betterleaks is
missing or fails. Jobs remain retryable and the panel shows unavailable-scanner
guidance. A durable SQLite queue receives repository work from
archived events and ref changes. Findings, scan queue, completed-commit tracking,
and precision reviews are stored in `<database_root>/credentials.sqlite`, separately
from events and ref history in `<database_root>/archive.sqlite`. Under the default
Docker setup these are `data/credentials.sqlite` and `data/archive.sqlite`.
On startup, it also backfills older archived
repositories. Completed repository/commit pairs are recorded so they are not
scanned again after new events or restarts.

Existing credential tables in `archive.sqlite` are moved automatically on
first open by the updated collector or panel. The destination is committed
before the old tables are removed; restarts can safely finish an interrupted
migration. Existing findings and completed scans are retained, and event
history and polling cursors are not reset. Upgrade both services together.
A small repository-notification outbox stays in the activity database so
committed events cannot lose their scan requests.

Open **Credentials** to see potential leaks grouped by repository, with the
commit, file, line, secret type, and expandable value. Expand a finding to see
**Credential / key** and its **Full source line**, including the assignment
name, whitespace, and surrounding text. New scans store source lines alongside
findings in `credentials.sqlite`. Older findings load their exact line from
the retained local commit when expanded; if the mirror is missing, the value
is still shown with an unavailable-context message. No remote lookup is made.
Lines over 64 KiB are explicitly labeled as truncated. Identical findings at
the same file/line across commits are combined, with a matching-commit count.
Owner, repository, and text filters apply before pagination. The tab refreshes
automatically and
shows queued, running, and failed work. The collector must be running to scan;
the panel only browses results and queues requests.

Use **Rescan all commits** in the Credentials tab to bypass completed scan
markers for **every known repository**, regardless of the current list filters.
The request is durable and repeated clicks during a queued/running full rescan
coalesce. Clicking also expedites failed jobs; if only failures remain, it starts
a fresh full pass instead of leaving completed work blocked behind them.
Old running workers cannot restore superseded results or finish a
new run's job. Event history, cursors, mirrors, and commit-user/email history
are untouched. Old raw findings remain available under **Show filtered
candidates**, labeled `superseded_scan`; the default list shows current results.
The collector also requests a one-time full rescan when adopting the new
Betterleaks scanner policy.

Scanning reads local retained Git history, including preservation refs, and
does not execute archived code, download additional repositories, or validate
credentials against external services. Live validation is explicitly disabled
with `--validation=false`; validation debugging and unsafe auto-loading of
repository configuration are also disabled. Findings are heuristic and can include
examples or false positives. Actual values are stored in `credentials.sqlite`,
not application logs.

Detection uses Betterleaks' built-in provider rules, generic secret rules,
token-efficiency filters, and curated allowlists. `.env` files and inline keys are scanned as
content, not automatically reported wholesale because of their filename.
Repository-supplied Betterleaks/Gitleaks configuration, ignore files, and inline allow
comments cannot disable scans of archived data. Findings use
`betterleaks:<rule-id>` types and are not passed back through the old homegrown
suppression heuristics. Composite credential components, such as a paired AWS
secret access key, are retained separately with their reported locations.
Neither Betterleaks nor this application proves that a
reported credential is live; examples, revoked keys, and false positives can
still appear.

Each unscanned commit's changes are inspected, including root commits and
merge-resolution changes. A secret carried unchanged into later commits is
not repeatedly reported for every descendant snapshot. Counts therefore
describe matching change commits, not every snapshot containing the value.
Retained old/deleted tips are included; unavailable Git objects cannot be
reconstructed from SQLite alone.

Legacy findings can still be reclassified locally without rereading commits. Review
decisions are versioned metadata; raw findings and scanned-commit records are
preserved. Low-confidence candidates are hidden by default. Select **Show
filtered candidates** to inspect them and their filtering reasons.
To review a standalone credential database, use:

```powershell
go run -mod=readonly ./cmd/github-archive-review-credentials -database 'C:\path\credentials.sqlite' -dry-run
go run -mod=readonly ./cmd/github-archive-review-credentials -database 'C:\path\credentials.sqlite'
```

These commands report counts only, never credential values. The second adds
review annotations; it does not delete archived findings or reset scan progress.
The command also accepts older standalone archive files that still contain
the legacy credential tables.

The rescan button is the normal way to start scanning over without deleting
files. For a complete scanner-database reset, stop the collector and panel, remove only
`credentials.sqlite` and any accompanying `credentials.sqlite-wal` and
`credentials.sqlite-shm` files, then restart both services. Known repositories
are queued again automatically. Keep `archive.sqlite` and the mirror directories:
they contain the activity history and source objects needed for the rescan.
Normal backups and moves should include the complete data directory, including
both databases and their SQLite sidecars.

Each commit's diff is limited to 64 MiB before invoking Betterleaks. Reports are
limited to 16 MiB, 4,096 findings, and 8 MiB of retained finding data; individual
values are capped at 64 KiB. Scanner processes are bounded and cancelable.
Oversized diffs remain incomplete while other commits can still make progress.
Failed, malformed,
or oversized reports do not mark a commit checked. Submodule repositories and
external LFS payloads are not downloaded. Only objects already in the local
mirror can be inspected. Back up the entire archive directory: a ZIP of only
the two SQLite files preserves results and history indexes, not the Git
objects required for a real rescan.

For Docker deployment, including an authenticated HTTPS setup for a server and
domain, see [DOCKER.md](DOCKER.md).
