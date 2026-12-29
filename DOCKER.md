# Docker deployment

Install Docker Engine with the Compose plugin. From the project directory,
create `archive-config` and copy your existing `config.yaml` into that directory
as `config.yaml` if the destination does not already exist. If you have no
existing config, copy `config.example.yaml` instead. For example, in PowerShell:

```powershell
New-Item -ItemType Directory -Force archive-config | Out-Null
if (!(Test-Path archive-config/config.yaml)) {
    if (Test-Path config.yaml) { Copy-Item config.yaml archive-config/config.yaml }
    else { Copy-Item config.example.yaml archive-config/config.yaml }
}
```

On a Linux server, use the equivalent commands from the project directory:

```sh
mkdir -p archive-config
if [ ! -e archive-config/config.yaml ]; then
  if [ -f config.yaml ]; then cp config.yaml archive-config/config.yaml
  else cp config.example.yaml archive-config/config.yaml; fi
fi
```

Edit the copied config to choose your targets. Keep `data_root: data` and
`token_env: GITHUB_TOKEN`: both services run in `/workspace`, and by default
the host `./data` directory is mounted at `/workspace/data`, preserving existing
local archive data in that directory. The directory containing
the config is mounted, so the panel can save edits atomically and the worker
can reload them. Do not add a token to the YAML.

By default the shared data directory contains `archive.sqlite` for events and ref history
and `credentials.sqlite` for credential findings, scan progress, reviews, and
the scanner queue. No additional mount or configuration is needed. Older
credential tables are migrated automatically when the updated service opens
the archive. Stop both old services before this first upgrade, then start the
updated collector and panel together. Keep the existing GitHub credential
available when recreating the collector, as described below.

The image includes digest-pinned Betterleaks 1.10.1 for offline credential scans.
Live credential validation is explicitly disabled. Compose uses an init process
for the collector so canceled scanner descendants are reaped.
No scanner installation or extra mount is needed inside the containers.
After rebuilding and restarting both services, the collector backfills using
the new rules. **Credentials → Rescan all commits** queues a full recheck of all
retained commits without resetting events or commit-user/email history. The
panel does not perform scans itself. Preserve the `repos/` mirrors: the SQLite
databases alone are insufficient to rescan source history.

For public targets no token is required. Optionally set `GITHUB_TOKEN` in the
shell that runs Compose for private targets and higher API limits. The
authenticated user feed is skipped when no token is available. Do not add a
token to the YAML or `.env` file.

To choose a different host data directory, create a `.env` file in the project
directory containing, for example:

```dotenv
ARCHIVE_DATA_DIR='C:/GitHub Archive/data'
```

Use an absolute path, or a path beginning with `./` relative to the project
directory. Both services mount this directory as `/workspace/data`; leave
`data_root: data` in the YAML. The launcher and ordinary Compose commands both
read `.env`. An `ARCHIVE_DATA_DIR` environment variable overrides this setting.
Changing the path selects a different archive; it does not move existing data.
To move an existing archive, stop both services, copy the entire old data
directory to the new location, and keep a backup until you verify the copy.

### Separate drives

To split storage, put these settings in the project's `.env`. You can leave
`ARCHIVE_DATA_DIR` at its existing value and move only the databases.

```dotenv
ARCHIVE_DATA_DIR='D:/GitHub Archive/history'
ARCHIVE_DATABASE_DIR='C:/GitHub Archive/database'
```

Both containers mount the same history at `/workspace/data` and databases at
`/workspace/database`. Keep `data_root: data` and omit `database_root` from
`archive-config/config.yaml`. Compose sets the database path inside both
containers when `ARCHIVE_DATABASE_DIR` is set. Without that setting the YAML
takes effect and both databases default to the history directory as before.
Use an SSD with local filesystem locking for SQLite. Keep both database
files and their sidecars together.

When splitting an **existing archive** follow these steps.

1. Run `docker compose stop archive panel` in the old deployment and stop any
   host processes using the data. Back up the entire archive while stopped.
2. Copy `archive.sqlite`, `credentials.sqlite` and all their accompanying
   `-wal`, `-shm` and `-journal` files, if present, to an empty SSD directory.
   Leave `repos/` and `users/` in place if keeping the current history location.
   Otherwise copy both trees, including hidden files, to the history drive.
3. Set the paths above, then run `docker compose up -d --build` with the
   collector's usual environment. The first open builds indexes on the SSD.
   A missing primary database in the new directory while the old one is
   still under `data_root` stops startup to prevent an accidental empty archive.
4. Verify the event and ref totals, worker heartbeat, and a historical file
   in the panel. Keep your original backup. Include both roots in future backups.

### Start the services

Stop any existing host archive worker and panel first. Running two workers
against the same mirrors can race, and host and container processes should
not concurrently access the same SQLite archive through a shared mount.
When moving an existing archive to another server, stop the old worker and
panel before copying the complete `data` directory, including SQLite files and
all mirrors, to the project directory on the server. Keep a backup until you
have checked the copied archive.

```sh
docker compose up -d --build
```

Open http://127.0.0.1:8765 on that machine. When provided, Compose forwards the
token only to the archive process; it is visible to Docker administrators through normal
container inspection. `docker compose down` preserves the bind-mounted archive
directory. Both services need the same config, data and database locations.
Go image version can be overridden via
`GO_VERSION` if needed.

## Optional internet access

Use a server you control, with DNS for a domain pointing to it and inbound TCP
ports 80 and 443 reachable. The base configuration still binds the panel port
only to server loopback. The optional Caddy service supplies HTTPS and requires
authentication on every route. Caddy obtains and renews its certificate;
keep its named volumes. A hostname and credentials are required before the
remote override will start. Set these values in the deployment shell, not in
the repository:

```sh
export ARCHIVE_DOMAIN=archive.example.com
export ARCHIVE_USERNAME=your_username
# Enter a strong password at Caddy's prompt. Keep the resulting bcrypt hash private.
docker run --rm -it caddy:2-alpine caddy hash-password
read -r -p 'Paste the password hash: ' ARCHIVE_PASSWORD_HASH
export ARCHIVE_PASSWORD_HASH
# Optionally set GITHUB_TOKEN in this shell for private GitHub data.
docker compose -f compose.yaml -f compose.remote.yaml up -d --build
```

Visit `https://archive.example.com` after DNS and certificate issuance. The
hostname must be a plain DNS name without a scheme, port, or path, and must
match the browser address. The password hash and GitHub token are available to
Docker administrators via container configuration; restrict Docker access.
The browser sends the password to Caddy over HTTPS. HTTP is used only to
redirect to HTTPS and for ACME validation. Keep port 8765 bound to loopback;
do not publish it externally. Docker mode trusts the host and all containers
attached to `panel_net`, so do not attach untrusted containers to that network
or give them Docker access. The panel is not an authentication boundary: use
the authenticated Caddy proxy for every external request.
