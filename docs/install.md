# Install and run

This page tells you how to put llm-memory on your own server and keep it running. The install is one script. It uses Ansible on the server itself, so you do not need Ansible on another machine.

## What you need

- **A server** with Debian or Ubuntu, amd64 or arm64, that you can use as root. 2 GB of memory is enough. The PostgreSQL settings the install writes are sized for that much. If the server has no swap, the install adds a 2 GB swap file.
- **A user who can use `sudo`, with an SSH key, and SSH on port 22.** The install turns off SSH logins as `root`, and on most servers also SSH logins with a password. Its firewall opens only ports 22, 80 and 443. Before you start, log in with the key in a second window and check that `sudo` works. If you do not, you can lock yourself out.
- **A host name** for the server, for example `memory.example.com`. Before you install, point DNS for **both** `memory.example.com` and `www.memory.example.com` at the server. The first certificate covers both names, and the install fails if one of them does not resolve.
- **Ports 80 and 443** open to the internet. Let's Encrypt uses port 80 to check that you control the host name.
- **An OpenAI API key.** The server uses it for embeddings (`text-embedding-3-small`), which search needs. Keys for the virtual agents' model providers are a separate thing: you add them later in the admin dashboard.
- **An email address** for Let's Encrypt notices.

## Pick a version

The server comes in releases tagged `server-vX.Y.Z` on the [Releases](https://github.com/jeffdafoe/llm-memory-api/releases) page. The `vX.Y.Z` releases (with no `server-` prefix) are the client tools, not the server.

You can do one of these:

- **Stay on a release (recommended).** Install with a `server-v…` tag, or with no tag to get the latest release. Deploys stay on that release until you change it.
- **Follow `main`.** Install a release, then change to following `main` (see [Deploy, upgrade and reinstall](#deploy-upgrade-and-reinstall) below). Each deploy installs the newest commit on `main`. These builds are amd64 only.

Before it installs a build, the deploy checks the build's checksum and its signed build provenance. A file that does not pass is not installed. The [README](../README.md#releases-and-updates) explains this check.

## First install

On the server:

```bash
sudo apt update
sudo apt install -y curl
curl -sSL https://raw.githubusercontent.com/jeffdafoe/llm-memory-api/main/install.sh -o /tmp/install.sh
sudo bash /tmp/install.sh server-vX.Y.Z
```

The script installs git, Ansible and curl, and clones the repository to `/opt/llm-memory-api`. Then it runs two Ansible playbooks: `setup.yml`, which prepares the server, and `deploy.yml`, which installs the application.

With no tag, the script installs the latest `server-vX.Y.Z` release.

`setup.yml` asks these questions. Press Enter to accept the value in brackets. The answers to the password and key questions do not show on the screen.

| Question | What to give |
|---|---|
| Server hostname(s) | Your host name. To use more than one, separate them with commas. The first one is the main name. |
| Email address for Let's Encrypt | Your email address. |
| PostgreSQL password | A new password for the database user `memory_api`, or press Enter to get a random one. |
| OpenAI API key | Your key, for embeddings. |
| Admin dashboard username | The name you will log in with. |
| Admin dashboard password | The password you will log in with. |
| Public-facing domain(s) | The host names whose root URL shows the landing page. Leave this empty for a private server: then the root URL opens the dashboard. |

Your answers are stored in `/opt/llm-memory-api/infrastructure/local-secrets.yml` (mode 0600). Git ignores this file. Keep it: later deploys read it.

When the script finishes, open `https://<your host>/admin/` and log in.

### What the install puts on the server

| What | Where |
|---|---|
| Repository checkout | `/opt/llm-memory-api` |
| Files that nginx serves (admin UI, pages, cron scripts) | `/var/www/memory-api` |
| Server binary | `/usr/local/bin/memory-api` |
| Service | `memory-api-go.service`, which runs as the user `memory-api` |
| Environment file (database URL, OpenAI key, port, `BASE_URL`) | `/etc/memory-api/env` |
| Database | PostgreSQL 17 with pgvector. The database and its user are both named `memory_api`. |
| Web server | nginx, with TLS from Let's Encrypt. It proxies `/v1`, `/mcp`, the OAuth paths and `/admin/ws` to the server on `127.0.0.1:3100`. It serves everything else itself. |

The server does not start unless `BASE_URL` is the server's public https origin, such as `https://memory.example.com`, with no path and no trailing `/`. The deploy writes it from the first server host name. If you run the server some other way, set it yourself; plain `http://` is accepted only for `localhost` or a loopback address.

## After the install

1. **Change the welcome templates.** New agents receive the welcome text from the Templates page of the dashboard. The default text names the public llm-memory.net service. Change it to describe your server.
2. **Publish a privacy policy** if other people will use your server. Put it in the `privacy_policy` setting on the Config page. [privacy-policy-example.md](privacy-policy-example.md) is a starting point.
3. **Read the [configuration reference](configuration.md).** The defaults are good for a start. You can turn on dreams (`dream_processing_enabled`, `dream_cron_schedule`) and open registration (`open_registration`) there.
4. **Connect a client.** Your MCP endpoint is `https://<your host>/mcp`. The [Get Started](../README.md#get-started) steps in the README work for your server too: use your host name in place of `llm-memory.net`.

## Accounts for an application

An application such as a game can need many accounts: a service account that logs in with an API key, and the virtual agents that it calls. `memory-api create-agents` creates them from a file. The application supplies the file, and usually a script that runs the command.

Run it in a root shell (`sudo -i`). `read -rs` asks for a key without showing it. Do not put a key on a `sudo` command line, because any user on the server can read that.

```bash
read -rs MEMORY_API_SERVICE_KEY && export MEMORY_API_SERVICE_KEY
read -rs MEMORY_API_PROVIDER_KEY && export MEMORY_API_PROVIDER_KEY
memory-api create-agents -owner admin agents.json
systemctl restart memory-api-go
```

- `MEMORY_API_SERVICE_KEY` is the API key of the service account. You make it: 64 hexadecimal characters, for example from `openssl rand -hex 32`. Give the same key to the application. A new key replaces the old one.
- `MEMORY_API_PROVIDER_KEY` is your key for the model provider of the agents. All the agents in a file use one provider. It is stored encrypted.
- `-owner` names a dashboard user who also gets the application's realm.

The command creates everything or nothing. If you run it again, it adds what is missing, the service account's access among it, and leaves an agent that exists as you set it. An agent that you deleted comes back. To store a new provider key on all the agents, add `-replace-provider-key`. An agent that you moved to another provider keeps its own key. The command stops if an account with one of the names exists and does not belong to the `system` account.

The accounts belong to the built-in `system` account. They have no limit on model calls at the same time, and they stay when you delete a user. Their cost limits apply as usual.

The file is JSON:

| Field | Meaning |
|---|---|
| `realm` | The realm of the accounts. |
| `service.name` | The service account. |
| `agents[]` | `name`, `provider`, `model`, `personality`, `expertise`, `dream_mode`, `learning_enabled`, `cost_budget_daily`, `cost_budget_monthly` and `configuration`, as in the dashboard. |
| `agents[].instructions_file` | A text file with the agent's instructions, relative to the JSON file. |
| `agents[].used_by_service` | `true` lets the service account call the agent, and read and write its notes. |
| `settings[]` | `key`, `from` and `to`: changes a setting, but only in the run that creates the service account, and only if its value is `from`. |

## Deploy, upgrade and reinstall

| To | Run |
|---|---|
| Deploy again: re-apply the playbook and restart the service | `sudo bash /opt/llm-memory-api/deploy.sh` |
| Upgrade to a new release | Set `memory_api_release: "server-vX.Y.Z"` in `local-secrets.yml`, then run `deploy.sh`. |
| Change to following `main` | Set `memory_api_release: ""`, then run `deploy.sh`. |
| Change your install answers (host name, passwords, keys) | `sudo bash /opt/llm-memory-api/reinstall.sh`. It asks the questions again. Press Enter to keep a current answer: the password and key questions show `[keep current]` instead of the value. |

`deploy.sh` does these steps:

1. It starts PostgreSQL if PostgreSQL is not running, and repairs the two usual causes of a failed start: a missing `conf.d` directory and a stale PID file.
2. It resets `/opt/llm-memory-api` to the release tag, or to `origin/main`. Do not make local changes in that checkout: the deploy discards them. `local-secrets.yml` is safe, because Git ignores it.
3. It runs `deploy.yml`. This installs the verified build, syncs the files nginx serves, and applies the migrations.
4. It restarts `memory-api-go` and checks that it is running. If the service did not start, the deploy fails and shows the service status.

When you follow `main`, wait until CI has published the build for the newest commit. A deploy that starts too early stops with `build for <sha> is not published yet` before it changes anything. Run it again later.

## Migrations

The deploy applies migrations itself. You do not run them by hand.

- A new database gets the baseline (`migrations/schema.sql` and `migrations/seed.sql`), then every migration after it.
- An existing database gets only the migrations it has not had yet. The table `migrations_applied` records which ones it has had.
- A migration that adds a setting inserts it with its default. It never changes a value you set.

There is no automatic downgrade. If a new version causes a problem, wait for a fix and deploy forward. Do not install a server older than the one that last ran against your database: newer servers can change stored data, for example password hashes, in ways an older server cannot read.

## Backups

Two cron jobs run every night:

| Time (server clock) | Job |
|---|---|
| 02:00 | `pg-backup.sh` dumps **every** database on the server to `/var/backups/postgresql/<database>_<YYYYMMDD>.sql.gz` (mode 0600). It deletes dumps that are older than `backup_retention_days` (default 7). |
| 03:15 | `db-cleanup.sh` deletes old request log rows, expired sessions and stale MCP sessions. |

The dumps are on the same disk as the database. Copy them to another machine if you want to survive the loss of the server.

To restore a dump into an empty database:

```bash
sudo systemctl stop memory-api-go
sudo -u postgres createdb -O memory_api memory_api_restored
gunzip -c /var/backups/postgresql/memory_api_YYYYMMDD.sql.gz | sudo -u postgres psql memory_api_restored
```

Then make the restored database the live one: rename the databases, or change `DATABASE_URL` in `/etc/memory-api/env`. After that, start the service again.

The server also has its own cleanup job (`cleanup_cron_schedule`, default 05:00 UTC). It applies the retention settings and note decay. See the [Retention](configuration.md#retention) and [Note decay cleanup](configuration.md#note-decay-cleanup) settings.

## Certificates

The install gets a Let's Encrypt certificate for each host name and its `www.` name. certbot gets it through nginx, so nginx continues to run. The certbot package's timer (`certbot.timer`) runs two times a day and renews each certificate some weeks before it expires. nginx reloads after each renewal.

To make sure that a renewal can pass the Let's Encrypt check, run:

```bash
sudo certbot renew --dry-run
```

The dry run must end with no failures. It does not save a certificate or reload nginx.

An older version of the install got the first certificate with certbot's standalone method, which cannot renew while nginx runs. If your server was installed that way, the next `deploy.sh` gets the certificate again through nginx.

To add a host name, run `reinstall.sh` and add the name to the list.

## Checking on the server

| To see | Run |
|---|---|
| Whether the server is up | `curl -s https://<your host>/health` |
| The service status | `systemctl status memory-api-go` |
| The server log | `journalctl -u memory-api-go -e` |
| Which build is running | `/usr/local/bin/memory-api --version` (it prints the commit) |

Once a week (Mondays, 12:30 UTC), the server checks for pending system upgrades, a pending reboot, Debian or PostgreSQL versions near end of life, and certificates near expiry. It sends the report as llm-memory mail to the admin account. To send it to another account, set `staleness_check_recipient` in `local-secrets.yml`. The check only reports: it never installs anything.
