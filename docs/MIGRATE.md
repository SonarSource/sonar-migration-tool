# Using `migrate` — Migrate All Projects

> **Quick decision guide**
> - Migrating **one** project and don't need to review intermediate files? Use **[`transfer`](TRANSFER.md)** — a single command that does everything.
> - Want the same multi-phase workflow but with prompts instead of typing each command? Use the **`wizard`** command — interactive and guided.
> - Want full control over each phase, multiple SonarQube Server instances, or to inspect / edit the mapping CSVs before pushing? You're in the right place — keep reading.

The `migrate` command is the **final phase** of a four-phase pipeline. You run it after `extract`, which also builds the mapping CSVs, to move configuration from one or more SonarQube Server instances into SonarQube Cloud. Use it when you need:

- To migrate **many** projects from one or more SonarQube Server instances.
- To review and edit the per-entity mapping CSVs (`gates.csv`, `profiles.csv`, `groups.csv`, `templates.csv`, `portfolios.csv`) before pushing to SonarQube Cloud.
- To resume a failed migration from the last completed task without redoing successful work.
- To audit intermediate files for compliance or change management.
- To script the phases independently in CI/CD pipelines.

---

## Migration Workflow

```
┌──────────────────────┐   ┌───────────┐   ┌──────────┐   ┌─────────┐
│ EXTRACT + CSVs       │──►│ ORG MAP   │──►│ VALIDATE │──►│ MIGRATE │
│ Phase 1              │   │ Phase 2   │   │ Phase 3  │   │ Phase 4 │
└──────────────────────┘   └───────────┘   └──────────┘   └─────────┘
```

> **Note on the diagram:** Phase 1 extracts the data, then groups the projects into organizations and writes the mapping CSVs. Phase 2 ("Org Map") is the human step of editing `organizations.csv`: you fill in the SonarQube Cloud org keys, and `migrate` reads the result. Before issue #503 the CSVs came from two separate commands, `structure` and `mappings`. They still work but are deprecated, see [STRUCTURE-MAPPINGS-DEPRECATED.md](STRUCTURE-MAPPINGS-DEPRECATED.md).

---

## Token permissions

| Token | Required permissions |
|---|---|
| **SonarQube Server** | Administer System, Quality Gates (read/write), Quality Profiles (read/write), Browse on all projects you want to migrate |
| **SonarQube Cloud** | Enterprise-level access, Admin on all target organizations |



---

## Configuration

The `extract`, `migrate`, `reset`, and `predictive-report` commands all read the same JSON config file. The recommended shape carries one top-level block of defaults and one `source` / `target` sub-block per side of the migration. `extract` reads `source`; `migrate` / `reset` read `target`; each command silently ignores the block that isn't its own.

```jsonc
{
  "concurrency": 10,
  "timeout": 60,
  "export_directory": "./migration-files",

  "source": {
    "url":   "http://sonarqube.example.com",
    "token": "squ_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
    "extract_type": "all",
    "pem_file_path": null,
    "key_file_path": null,
    "cert_password": null,
    "target_task": null,
    "extract_id":  null
  },

  "target": {
    "url":   "https://sonarcloud.io/",
    "token": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
    "enterprise_key": "your-enterprise",
    "edition": "enterprise",
    "run_id": null,
    "target_task": null
  }
}
```

A full example lives at [`examples/config.unified.example.json`](../examples/config.unified.example.json) and a JSON Schema for editor autocomplete at [`schemas/config.schema.json`](../schemas/config.schema.json). Add the schema to your editor by referencing it in `.vscode/settings.json` or by adding a `"$schema"` pointer at the top of your config.

The three legacy shapes (flat top-level keys, `extract` / `migrate` sub-objects, and `sonarqube` + `sonarcloud` side-sectioned) still parse — existing configs keep working.

**Precedence:** CLI flags override values from the config file when both are provided. `--export_directory` on the CLI wins over `export_directory` in the config when explicitly set.

For deeper config reference, see [ADVANCED-CONFIG.md](ADVANCED-CONFIG.md).

---

## Step-by-step guide

Run each command using the installed binary: `sonar-migration-tool <command> [args]`

> The default `--export_directory` is `./migration-files` (created in the current working directory). You can override it with the `--export_directory` flag or the `export_directory` field in the JSON config. Every command prints `See sonar-migration-tool output results in <directory>` when it finishes.

### Step 1 — Create a working directory

```bash
mkdir sonar-migration && cd sonar-migration
mkdir files
```

All subsequent commands assume you are running from inside this directory.

### Step 2 — Extract

Connect to SonarQube Server and export all the data needed for migration.

```bash
sonar-migration-tool extract --source_url <URL> --source_token <TOKEN> --export_directory ./files/ [--concurrency 25] [--timeout 60]
```

| Flag | Description |
|---|---|
| `--config` | Path to a JSON configuration file (see [ADVANCED-CONFIG.md](ADVANCED-CONFIG.md)) |
| `--extract_id` | Resume a previous extraction by its ID |
| `--target_task` | Run a specific task (with its dependencies) |
| `--concurrency` | Max concurrent requests (default: server-detected) |
| `--timeout` | Request timeout in seconds. The project lookup and profile comparison, which page through results, wait up to twice this. |
| `--extract_type` | Type of extract to run |
| `--export_directory` | Output directory (default: `./migration-files`) |
| `--skip_project_data_migration` | Skip the issue / source / SCM-blame extract (project data is extracted by default) |
| `--group_name_regexp` | Regexp pattern of user group names to extract, implicitly anchored (`^...$`). Omit to extract every group. |
| `--branch_regexp` | Regexp pattern of branch names to extract, implicitly anchored (`^...$`) — a plain name matches only itself. Omit to extract every branch. The main branch is always extracted regardless of match. |
| `--portfolio_key_regexp` | Regexp pattern of the portfolio keys to extract, implicitly anchored (`^...$`) — a plain key matches only itself. Omit to extract every portfolio. Mutually exclusive with `--portfolio_name_regexp`. Run repeatedly with different patterns to handle a large instance's portfolios in slices (#666). |
| `--portfolio_name_regexp` | Regexp pattern of the portfolio names to extract, implicitly anchored (`^...$`) — a plain name matches only itself. Omit to extract every portfolio. Mutually exclusive with `--portfolio_key_regexp`. Run repeatedly with different patterns to handle a large instance's portfolios in slices (#666). |
| `--migrate_history` | **opt-in (v1.2).** Also extract a bounded set of historical analysis snapshots (date + project-level measures) per project's main branch, so `migrate --migrate_history` can replay them. Off by default — no extra API calls unless set. See [Project history migration](TRANSFER.md#project-history-migration---migrate_history--poc) |
| `--history_max_points` | Max historical snapshots selected per project when `--migrate_history` is set (default: `0`, no cap) |
| `--history_min_interval_days` | Minimum spacing, in days, between two selected snapshots when `--migrate_history` is set (default: `0`, no spacing rule) |
| `--project_key_regexp` | Regexp pattern of project keys to extract, implicitly anchored (`^...$`) — a plain key matches only itself. Omit to extract every project. It also narrows the DevOps-binding projects always extracted for `organizations.csv` when `--objects` leaves out `projects` (#688). Also settable via the config file's top-level `project_key_regexp`, or `source.project_key_regexp` to scope extract independently of migrate (#536, #592). The deprecated `--project_key`/`project_key` still work but log a warning; `--project_key_regexp` takes precedence if both are set. |
| `--pem_file_path` | Client certificate PEM file (mTLS) |
| `--key_file_path` | Client certificate key file (mTLS) |
| `--cert_password` | Client certificate password (mTLS) |

When the extract succeeds, `extract` also groups the projects into organizations and writes every CSV that `migrate` needs: `organizations.csv`, `projects.csv`, `gates.csv`, `profiles.csv`, `groups.csv`, `templates.csv` and `portfolios.csv`. This is what the `structure` and `mappings` commands used to do (issue #503). With `--config`, a config file that names a single target organization pre-populates `sonarcloud_org_key`, as `structure --config` did.

`extract` includes every extract in the export directory, so for multiple servers you run it once per server and the CSVs cover all of them. When `organizations.csv` or `projects.csv` already exists, `extract` first copies it to `<name>.csv.bak-<timestamp>` and logs a `WARN` naming the copy. The filled-in `sonarcloud_org_key` values are carried into the regenerated files automatically: organizations are matched by server URL, SonarQube organization key and binding key, and projects by server URL and project key. `organizations.csv` only grows: every existing row keeps its place and its `sonarcloud_org_key`, and new organizations are appended. A row that no extracted project uses any more (for example, every project of that DevOps organization was bound elsewhere since) is kept with a `project_count` of 0 and a `WARN`, so extracting slices never removes an organization mapping. In `projects.csv`, values whose rows no longer exist remain in the backup and are not carried. A `WARN` also identifies new organization rows that still need a key. Review the regenerated CSVs after extracting. Whatever `--objects` selects, `extract` always extracts the DevOps platform settings and the projects with their DevOps bindings, the data `organizations.csv` is built from, so the CSVs are written and `organizations.csv` is complete even when `--objects` leaves out `projects` or `settings`. Of those categories, only this data is extracted. A `--project_key_regexp` slice still narrows the projects. (Issue #688.)

### Step 3 — Edit `organizations.csv`

Open `files/organizations.csv` in any spreadsheet editor or text editor. Fill in the `sonarcloud_org_key` column with the key of the SonarQube Cloud organization where each group of projects should be migrated.

Example:

```csv
server_url,sonarcloud_org_key
http://localhost:9000,my-cloud-org-key
```

Save the file when you are done.

> **Sending individual projects elsewhere:** `organizations.csv` has one row per DevOps binding, so every project that was never bound on SonarQube Server shares the server-URL row and lands in the same organization. To dispatch those projects across several organizations, fill in the `sonarcloud_org_key` column in `projects.csv` — see [Mapping unbound SonarQube Server projects](MAPPING-UNBOUND-PROJECTS.md). A project bound to GitHub.com, GitLab.com, Bitbucket Cloud or Azure DevOps Services cannot be redirected and the override is ignored with a `WARN`. (Issue #612.)

> **Shortcut for single-org migrations:** if every project on every server is going to land in the same SonarQube Cloud organization, you can skip this step and pass `--default_organization <org-key>` (or set `target.default_organization` in the config file) when running `migrate` in Step 4. The tool fills `sonarcloud_org_key` for every row in `organizations.csv` automatically. If you have already mapped any row by hand, the flag is ignored and a `WARN` is logged. (Issue #281.) Running `extract --config` with that same config file fills the column in straight away, and `predictive-report` applies the same default, so a preview run agrees with the migration. (Issue #566.)

### Step 4 — Migrate

Push everything to SonarQube Cloud. You'll need your SonarQube Cloud admin token and enterprise key.

```bash
sonar-migration-tool migrate --target_token <TOKEN> --enterprise_key <ENTERPRISE_KEY> --export_directory ./files/ [--run_id <id>]
```

| Flag | Description |
|---|---|
| `--config` | Path to a JSON configuration file |
| `--run_id` | Resume a failed migration from the last completed task |
| `--target_task` | Run a specific migration task (with its dependencies) |
| `--default_organization` | SonarQube Cloud organization key applied to every project when `organizations.csv` has no mapping. Ignored (with a WARN) if any row already carries a `sonarcloud_org_key`. Useful for small instances where every SQS project migrates into one SQC org. |
| `--edition` | SonarQube Cloud license edition |
| `--group_name_regexp` | Regexp pattern of user group names to migrate, implicitly anchored (`^...$`). If not set, operates on whatever groups were actually extracted. |
| `--force` | Also create the groups and permission templates nothing references, which `groups.csv` / `templates.csv` leave out. Requires an explicit `--objects` selection (`groups` and/or `pt`; other categories migrate as without it, with a `WARN`). Forced groups get no permissions or memberships, and need an extract made by this version; forced templates are never made default. Only added when every organization maps to one SonarQube Cloud organization (or `--default_organization` is set). `--group_name_regexp` / `--permission_template_regexp` still apply. See [ADVANCED-CONFIG.md](ADVANCED-CONFIG.md#migrate) (#739). |
| `--branch_regexp` | Regexp pattern of branch names to migrate, implicitly anchored (`^...$`) — a plain name matches only itself. If not set, implicitly operates on whatever branches were actually extracted. The main branch is always migrated regardless of match. |
| `--portfolio_key_regexp` | Regexp pattern of the portfolio keys to migrate, implicitly anchored (`^...$`) — a plain key matches only itself. Omit to migrate every portfolio. Mutually exclusive with `--portfolio_name_regexp`. Run repeatedly with different patterns to handle a large instance's portfolios in slices (#666). |
| `--portfolio_name_regexp` | Regexp pattern of the portfolio names to migrate, implicitly anchored (`^...$`) — a plain name matches only itself. Omit to migrate every portfolio. Mutually exclusive with `--portfolio_key_regexp`. Run repeatedly with different patterns to handle a large instance's portfolios in slices (#666). |
| `--migrate_history` | **opt-in (v1.2).** Replay each project's extracted historical analysis snapshots as separate, backdated analyses on the target's main branch, before the regular current-snapshot import. Requires `extract` to have run with `--migrate_history` too. Off by default. See [Project history migration](TRANSFER.md#project-history-migration---migrate_history--poc) |
| `--project_key_regexp` | Regexp pattern of source project keys to migrate (only applies when the `projects` category is selected via `--objects`), implicitly anchored (`^...$`) — a plain key matches only itself. If `extract` was already narrowed via its own `--project_key_regexp`, this can only narrow further, never widen past what was extracted. Also settable via the config file's top-level `project_key_regexp`, or `target.project_key_regexp` to scope migrate independently of extract (#536, #592). The deprecated `--project_key`/`project_key` still work but log a warning; `--project_key_regexp` takes precedence if both are set. Not to be confused with `--project_key_pattern` (the target-key rendering template). |
| `--target_url` | SonarQube Cloud URL (default: `https://sonarcloud.io/`) |
| `--concurrency` | Max concurrent requests |
| `--export_directory` | Directory containing SonarQube exports (default: `./migration-files`) |

---

## Multi-server migration

If you are migrating from multiple SonarQube Server instances:

1. **Extract from each server separately**: run `extract` once per server, each time pointing to a different URL and token, with the same `--export_directory`. Each run rebuilds the CSVs from every extract in the directory.
2. **Edit `organizations.csv`**: fill in the `sonarcloud_org_key` for each server row. You can do this after each extract: later extracts carry the values forward for matching rows and warn about values that need review. The previous CSV is also saved as a `.bak-<timestamp>` copy.
3. **Run `migrate`** as described above. The tool handles all servers in one pass.

---

## Resuming failed operations

If a step fails partway through, you can pick up where you left off:

```bash
# Resume an extraction
sonar-migration-tool extract --source_url <URL> --source_token <TOKEN> --extract_id <PREVIOUS_EXTRACT_ID> --export_directory ./files/

# Resume a migration
sonar-migration-tool migrate --target_token <TOKEN> --enterprise_key <ENTERPRISE_KEY> --run_id <PREVIOUS_RUN_ID> --export_directory ./files/
```

The tool tracks which tasks have already completed and skips them automatically. For `extract`, a task that was cut off part-way runs again from the start, so a resumed extract is never silently incomplete; see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#resuming-a-failed-extract---extract_id).

---

## Additional commands

### `report` — generate a migration readiness or maturity report

```bash
sonar-migration-tool report --report_type migration --export_directory ./files/
```

### `predictive-report` — preview the migration before you commit

Generates the same PDF migration summary the `migrate` step produces, but *before* migrating — from the output of `extract` and the user-edited mapping CSVs. Useful to preview how the migration will go without touching SonarQube Cloud.

```bash
sonar-migration-tool predictive-report --export_directory ./files/

# Or read export_directory from the same JSON config used by extract / migrate
sonar-migration-tool predictive-report --config extract-config.json
```

Output: `<export_directory>/predictive_migration_summary.pdf`. The `--config` flag accepts the same configuration file shape as `extract` or `migrate`; `export_directory` and `target.default_organization` are read from it. An explicit `--export_directory` flag overrides whatever the config file carries.

If `organizations.csv` carries no `sonarcloud_org_key` on any row, the target organization is taken from `--default_organization` or the config file's `target.default_organization` and stamped onto every row first, exactly as `migrate` would, so the prediction matches the migration it predicts. An already-mapped `organizations.csv` always wins, and the supplied default is then ignored with a `WARN`. When nothing is mapped and no default is available, a `WARN` says so rather than the report silently claiming that nothing will migrate. Neither step calls SonarQube Cloud. (Issue #566.) A per-project `sonarcloud_org_key` in `projects.csv` is honoured too, so the report predicts each project in the organization the override sends it to. (Issue #612.)

The Global Settings section is included with the SQS-only settings predicted to be Skipped (Setting Key column, sorted alphabetically). SonarQube Cloud API errors or rate-limiting cannot be predicted ahead of time, so they have no row in the Failed bucket.

**Sample report:** [`examples/predictive_migration_summary.pdf`](../examples/predictive_migration_summary.pdf)

### `analysis_report` — summarize a migration run

Parse `requests.log` into a CSV summary of API call outcomes:

```bash
sonar-migration-tool analysis_report <RUN_ID> --export_directory ./files/
```

### `reset` — undo a bad migration

Deletes all content in every org in the enterprise:

```bash
sonar-migration-tool reset <TOKEN> <ENTERPRISE_KEY> --export_directory ./files/
```

> **Warning:** `reset` is destructive. It deletes all migrated projects, quality profiles, quality gates, and organization configurations.

---

## After you migrate

1. Verify projects appear in SonarQube Cloud and are linked to repositories.
2. Verify quality gates and profiles are correct.
3. Re-scan all projects — unless project data was imported, historical data does not transfer.
4. Update CI/CD pipelines to point to SonarQube Cloud (`SONAR_TOKEN` and `SONAR_HOST_URL`).
5. Generate a final report for the records:
   ```bash
   sonar-migration-tool report --report_type migration --export_directory ./files/
   ```

---

## Tips for larger instances

For a step-by-step strategy that migrates a large instance in tranches (foundational objects first, then groups, projects and portfolios in slices), see [Migrating large instances in tranches](migrating-large-instances.md).

- Create a dedicated migration user in SonarQube Cloud with enterprise admin permissions.
- Test with a subset first using `--target_task` to migrate specific entities.
- Review the CSV mappings before running `migrate`.
- Monitor `files/<run_id>/requests.log` for API errors.
- Use `--config` with a JSON file for repeatable, scripted migrations.
- For large instances (50,000+ projects), lower concurrency and increase timeout:
  ```bash
  sonar-migration-tool extract --source_url <URL> --source_token <TOKEN> --concurrency 10 --timeout 120 --export_directory ./files/
  ```

---

## Output files reference
<!-- updated: 2026-06-05_14:00:00 -->

| File | Description |
|---|---|
| `extract.json` | Metadata about the extraction (timestamps, server info, etc.) |
| `requests.log` | Log of all API requests made during extraction |
| `results.*.jsonl` | Raw extracted data in JSON Lines format (one file per entity) |
| `organizations.csv` | Server-to-organization mapping (you edit this). Written by `extract`. |
| `<name>.csv.bak-<timestamp>` | Copy of an existing `organizations.csv` or `projects.csv`, saved by `extract` before it rewrites the file (issue #503). The deprecated `structure` command rewrites the file the same way, and also saves the previous copy as `projects.csv.bak-<timestamp>`. |
| `projects.csv` | List of all extracted projects. Its `sonarcloud_org_key` column is an optional per-project organization override you may edit — see [Mapping unbound SonarQube Server projects](MAPPING-UNBOUND-PROJECTS.md). Its `shared_repo_binding` column flags projects whose DevOps platform repository binding is shared with another project without `monorepo` enabled on SonarQube Server — SonarQube Cloud allows only one non-monorepo project per repository, so flagged projects will collide at migrate time unless you enable `monorepo` for them on SonarQube Server and re-run `extract`. (Issue #622.) |
| `gates.csv` | Quality Gate mappings |
| `profiles.csv` | Quality Profile mappings |
| `groups.csv` | Group mappings |
| `templates.csv` | Permission Template mappings |
| `portfolios.csv` | Portfolio mappings |
| `predictive_migration_summary.pdf` | Output of the `predictive-report` command — [sample](../examples/predictive_migration_summary.pdf) |
| `migration_summary.pdf` | Migration summary (PDF), written to the export directory on completion and cumulative over every `migrate` run since the latest `reset` — [sample](../examples/migration_summary.pdf) |
| `migration_summary.md` | Migration summary (Markdown), written alongside the PDF on completion, with the same cumulative scope — [sample](../examples/migration_summary.md) |
| `run_meta.json` | Per-phase / per-task timing and `overall_status` (`success` \| `partial` \| `failed`); written on completion, including failed runs |
| `run_events.jsonl` | JSON Lines stream of run events mirrored from the logger by the tee slog handler; parsed by the summary collector |
| `<export_directory>/<run_id>/requests.log` | Per-run request log for migrations |

---

## Version support

Supports SonarQube Server 6.3+. Authentication auto-detects version (Basic auth < 10, Bearer token ≥ 10). Edition-aware: Community, Developer, Enterprise, Data Center.
