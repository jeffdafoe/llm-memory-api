# llm-memory documentation

These pages are for a person who runs their own llm-memory server. To connect an MCP client to a server that already runs, see [Get Started](../README.md#get-started) in the main README.

| Page | What it covers |
|---|---|
| [Install and run](install.md) | What you need, the first install, upgrades, migrations, backups, certificates. |
| [Configuration reference](configuration.md) | Every setting in the `config` table, with its default. Generated from `migrations/seed.sql`. |
| [Privacy policy example](privacy-policy-example.md) | A starting point for the policy your server shows at `/privacy`. |

`schema.sql` in this folder is an older schema dump. It is not kept up to date. The install uses `migrations/schema.sql` and the migrations that come after it.

## Generated pages

Do not edit `configuration.md` by hand. It is written from the config rows in `migrations/seed.sql`:

```bash
cd go/server
go run ./cmd/docgen
```

The tests in `go/server/internal/configdocs` fail in CI when the page is out of date, or when the server reads a config key that has no row with a description in `seed.sql`.
