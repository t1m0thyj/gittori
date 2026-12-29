# Gittori

Scheduled backups of your GitHub repositories, with a small web dashboard. One Go binary in an Alpine container.

![Dashboard](docs/dashboard.png)

- Backs up any number of GitHub users, organizations and teams, including private repositories and wikis
- Runs on a cron schedule or on demand
- Browse files, history and diffs of every branch and tag, with syntax highlighting
- Light and dark theme: switch at the top right, or set the default and an accent color under **Settings**
- Filter the list by account, and hide private, forked or archived repositories
- Shows a log for each run, with failing repositories listed first
- Can include issues and pull requests with their discussions, readable in the dashboard
- Keeps backups of repositories that were deleted from GitHub, or deletes them after a waiting period
- Keeps the old version when the default branch is overwritten on GitHub, and checks backups for damage
- Copies all branches or only the default one, always with full history
- Uses about 10 to 15 MB of memory

Backups are plain `git clone --mirror` repositories, so you never need Gittori to restore them.

## Getting started

You need Docker with Compose. All settings are in `.env`, so [docker-compose.yaml](docker-compose.yaml) doesn't need to be edited:

```sh
cp .env.example .env                        # then set the password, backup folder, time zone, UID and GID
mkdir -p config /volume1/Backups/gittori   # your backup folder, as the user that should own it
docker compose up -d --build
```

Open `http://<host>:8181` and sign in with your password and any username (no login if you left the password empty). Add an account under **Settings**, then choose **Back up now** at the top of that page.

![Settings](docs/settings.png)

### Accounts and tokens

| To back up | Enter | Token |
|---|---|---|
| A user | `octocat` | Only needed for private repositories, and must belong to that user |
| An organization | `my-org` | Only needed for private repositories |
| A team's repositories | `my-org/my-team` | Always needed |

Use a [fine-grained token](https://github.com/settings/personal-access-tokens) with read-only access to **Contents** and **Metadata**. Teams also need read-only access to the organization's **Members**. If wikis are skipped with a fine-grained token, try a classic token with the `repo` scope.

You can enter a token per account under **Settings**, or set `GITHUB_TOKEN` in `.env` to use one for every account that has none of its own. Run `docker compose up -d` after changing it.

### What to copy

| Setting | Copies |
|---|---|
| Everything | All branches and tags, plus the commits of every pull request. This can be large for popular repositories. |
| All branches and tags | No pull requests, except those from branches in the same repository |
| Only the default branch and its tags | The smallest backup |

Wikis always include all branches. Switching to a smaller setting removes the rest from existing backups on the next run.

### Issues and pull requests

Tick **Issues** or **Pull requests** for an account to also save their text, comments and reviews. The first run fetches everything, later ones only what changed. **Issues** at the top lists them across all repositories, except archived ones. Those are listed on the repository's own page.

- They are stored next to each repository in `<name>.issues`, as one JSON file per issue with the data GitHub returned, so they can be read without Gittori. They can't be put back on GitHub as they were.
- Fine-grained tokens also need read-only access to **Issues** or **Pull requests**, whichever you back up.
- GitHub allows 5000 requests per hour with a token, but only 60 without one. When they are used up, the run waits, after all repositories have been backed up. Each pull request takes one request the first time.
- Markdown is formatted, except HTML in it, of which only the text is shown. Images and other attachments are not downloaded, only their links are kept. Issues and comments that are deleted on GitHub stay in the backup.

![Issues](docs/issues.png)

### Repositories deleted from GitHub

Their backups are kept unless you tick **Delete backups of repositories no longer on GitHub** for the account and choose how many days to wait. Renamed repositories, and ones your token can no longer access, look the same as deleted ones, so leave enough time to notice. Nothing is deleted while GitHub can't be reached or rejects the token.

Backups are not deleted when you skip a repository or remove its account. Delete those folders yourself.

### Where details are stored

Settings, tokens and run history are in `config/gittori.json`. Each backup also describes itself in the files git has for that, which cgit and gitweb can read too:

- `description`: the repository's description. Its modification date is the time of the last backup.
- `config`: `gitweb.owner`, plus `gittori.private`, `gittori.fork` and `gittori.archived`

If `gittori.json` is lost, Gittori lists the existing backups again from these files when it starts. You then only need to add your accounts and other settings. Backups it can't match to a repository on GitHub are kept and never deleted automatically.

## Browsing and logs

![Viewing a file](docs/file.png)

![Backup log](docs/log.png)

## Restoring

Each repository is stored in `<backup folder>/<owner>/<name>.git`. Clone it to get your files back:

```sh
git clone /volume1/Backups/gittori/octocat/hello-world.git
```

Or push everything to a new, empty repository:

```sh
cd /volume1/Backups/gittori/octocat/hello-world.git
git push --mirror <new repository URL>
```

GitHub rejects the `refs/pull/*` part of a mirror push. Branches and tags are still restored.

Existing mirror clones placed at the same path are updated instead of downloaded again.

## Good to know

- **The default branch never loses history.** If it is force-pushed or deleted on GitHub, the old version is kept for good. It is listed under **Overwritten on GitHub** in the branch menu, and stored as `refs/gittori/kept/<time>/<branch>`. Other branches and tags follow GitHub, including deletions. Use snapshots of the backup folder if you need older versions of those.
- **Backups are checked for damage** about every 30 days, including ones that are gone from GitHub. This verifies checksums and that nothing is missing, and doesn't complain about unusual but intact commits. A damaged backup is shown as failing until it is replaced: move its folder away and run a backup to download it again. The old folder may still hold overwritten versions.
- **Keep a second copy elsewhere.** Everything here is on one machine.
- **Not included:** release files, attachments in issues, and Git LFS files. Issues and pull request discussions are only included if you turn them on.
- **Tokens** entered in the dashboard are stored unencrypted in `config/gittori.json`, readable only by its owner. `GITHUB_TOKEN` stays in `.env` and is not copied there. They are never written to the backups or logs.
- **The password is optional.** Without `DASHBOARD_PASSWORD`, anyone who can open the dashboard can read your private code and change settings. Only leave it empty on a network you trust, or behind a reverse proxy that handles the login.
- **Use HTTPS outside your home network.** The password is sent with every request, so put a reverse proxy with TLS in front.

## Health check

The container is marked unhealthy when the last backup failed, and recovers after the next successful one. Runs that are in progress or were stopped don't count. Some reverse proxies, such as Traefik, hide unhealthy containers. In that case, change `/healthz/backup` to `/healthz` in [docker-compose.yaml](docker-compose.yaml) to only check that the dashboard is up.

## Memory use

Gittori itself used 9 to 15 MB in tests on x86-64 Linux, both idle and after backing up and browsing. Syntax highlighting runs in the browser, using a bundled copy of [highlight.js](https://highlightjs.org) (BSD-3-Clause) that is only loaded when viewing a file.

git runs as a separate process during backups and needs more for large repositories. It is configured to favor low memory over speed.

Linux also keeps recently used files in memory, and some tools count that as used by the container. Gittori releases it after each backup, so the number may be high while one is running. Browsing large repositories can raise it again. Other programs can use this memory whenever they need it.

## Environment variables

| Variable | Default | |
|---|---|---|
| `DASHBOARD_PASSWORD` | | No login if empty |
| `GITHUB_TOKEN` | | For accounts without their own token |
| `TZ` | UTC | Time zone of the schedule and logs |
| `GITHUB_API_URL` | `https://api.github.com` | For GitHub Enterprise Server: `https://<host>/api/v3` |
| `LISTEN_ADDR` | `:8080` | |
| `CONFIG_DIR` | `/config` | Settings and the logs of the last 200 runs |
| `DATA_DIR` | `/data` | Backups |

## Development

Needs Go 1.27 and git.

```sh
go test ./...
DASHBOARD_PASSWORD=dev CONFIG_DIR=./config DATA_DIR=./config/data go run .
```

## License

Apache-2.0. See [NOTICE](NOTICE) for the bundled software.
