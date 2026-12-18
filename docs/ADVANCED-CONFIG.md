# Advanced configuration reference

This page lists **every** option `sonar-migration-tool` accepts — JSON config fields and equivalent CLI flags side by side. The main [README](../README.md) covers the day-to-day flags; consult this page when you need the rarely-touched switches (mTLS, per-task resume, edition tuning, legacy config shapes).

## Contents

- [Configuration file shape](#configuration-file-shape)
- [All parameters reference](#all-parameters-reference)
- [Top-level fields](#top-level-fields)
- [`source` block — consumed by `extract`](#source-block--consumed-by-extract)
- [`target` block — consumed by `migrate` / `reset`](#target-block--consumed-by-migrate--reset)
- [Project key renaming strategy](#project-key-renaming-strategy)
- [Per-command CLI flags](#per-command-cli-flags)
- [SonarQube Cloud API rate limiting handling](#sonarqube-cloud-api-rate-limiting-handling)
- [HTTP User-Agent](#http-user-agent)
- [Log redaction (`--redact_logs`)](#log-redaction---redact_logs)
- [Legacy config shapes](#legacy-config-shapes)
- [Security tips](#security-tips)

---

## Configuration file shape

The recommended shape ("unified config") carries one top-level block of defaults plus `source` and `target` sub-blocks. Each command reads only what's relevant to it:

| Command | Reads |
|---|---|
| `extract` | top-level + `source`; also `target.default_organization`, to pre-populate `organizations.csv` (#503) |
| `structure`, `mappings` (deprecated) | top-level; `structure` also reads `target.default_organization` |
| `predictive-report` | top-level + `target.default_organization` |
| `migrate`, `reset` | top-level + `target` |
| `transfer` | top-level + `source` + `target` |

Complete annotated example: [`examples/config.unified.example.json`](../examples/config.unified.example.json). Minimal example: [`examples/config.minimal.example.json`](../examples/config.minimal.example.json). JSON Schema for editor autocomplete: [`schemas/config.schema.json`](../schemas/config.schema.json).

---

## All parameters reference

Every parameter the tool accepts, its JSON location, the equivalent CLI flag, where it applies, its default, and whether it's mandatory. **CLI flags always override the config file.** The sections after this one give the same information grouped by block with extra prose; this table is the at-a-glance index. Authoritative source: [`schemas/config.schema.json`](../schemas/config.schema.json).

Only `source.url` / `source.token` (for `extract`) and `target.url` / `target.token` (for `migrate` / `reset`) are mandatory; everything else has a default or is optional.

### Top-level fields

| Parameter | CLI flag | Commands | Default | Required | Role |
|---|---|---|---|:--:|---|
| `concurrency` | `--concurrency` | all | `10` | No | Max parallel HTTP calls. Overridable per block via `source`/`target`. |
| `max_number_of_branches` | `--max_number_of_branches` | extract, migrate, transfer | `10` | No | Max long-lived branches extracted and migrated per project (`0` = default, negative rejected). Over the limit, `main`/`master`/`develop` are kept first, then `release*` branches, then the rest, most recently analyzed first. Migration time grows roughly linearly with the branch count. Overridable via `source.` / `target.max_number_of_branches` (#716). |
| `project_data_build_concurrency` | `--project_data_build_concurrency` | migrate | `4` | No | Max number of scanner reports built at once during project-data migration. Lower it if the migration runs out of memory on a large instance; raise it toward `concurrency` if report building is the bottleneck. Overridable via `target.project_data_build_concurrency`. |
| `redact_logs` | `--redact_logs` | all | `true` | No | Mask personal data and source code in log output. Accepts a JSON boolean or a string (`"false"`, `"off"`, `"no"`, `"0"`). The CLI flag wins over the config file. See [Log redaction](#log-redaction---redact_logs). |
| `timeout` | `--timeout` | extract, migrate, sync-issues, transfer | `60` | No | HTTP request timeout in seconds. Paginated reads by `extract` (and the extract step of `transfer` and `sync-issues`), and `migrate`'s project lookup and profile comparison, wait up to twice this; `migrate`'s issue and hotspot sync does not. Overridable per block. |
| `export_directory` | `--export_directory` (`--export_dir` on `transfer`) | all | `./migration-files` | No | Root directory for extract / migrate output. |
| `skip_issue_sync` | `--skip_issue_sync` | extract, migrate, transfer | `false` | No | Skip the final per-issue / per-hotspot metadata sync (#299). Accepts `true`/`on`/`yes`/`1` (case-insensitive). CLI flag is a one-way override. |
| `skip_project_data_migration` | `--skip_project_data_migration` | extract, migrate, transfer | `false` | No | Skip the entire project-data migration (import + trailing sync). Implies `skip_issue_sync` (#303). |
| `objects` | `--objects` | extract, migrate | every category | No | Comma-separated (CLI) or array (config file) list of object categories to process: `settings`, `permission_templates`, `quality_profiles` (`qp`), `quality_gates` (`qg`), `projects`, `portfolios`, `groups`, `license_profiles` (`lp`, accepted but not yet implemented). Omit to process everything. When set without `projects`, no project is created/extracted/migrated. #536. |
| — (CLI only) | `--force` | migrate | `false` | No | Also create the selected objects that nothing references, which the CSVs leave out: groups with no global permission and no reference from a mapped project, template or quality profile (built-ins excepted), and permission templates whose project key pattern matches no mapped project. Requires an explicit `objects` selection; supports `groups` and `permission_templates` (`pt`) only, other categories log a `WARN` and migrate as usual. `group_name_regexp` / `permission_template_regexp` still apply. Forced groups get no permissions or memberships; forced templates are never made default. Added only when `organizations.csv` maps every organization to one SonarQube Cloud organization (or `default_organization` is set), otherwise a `WARN` lists them. Forcing groups needs an extract made by v1.5 or later (`getGroupInventory`). #739. |
| `project_key_regexp` | `--project_key_regexp` | extract, migrate, transfer, sync-issues | every project | Yes (transfer only) | Regexp pattern of project keys to process, implicitly anchored (`^...$`) — a plain key matches only itself. **Required on `transfer`** (project-scoped by design, #529); optional on `extract`/`migrate`/`sync-issues`, where on `extract`/`migrate` it only applies when `projects` is selected (or `objects` is unset) (#536). Settable independently for `extract` (source side) and `migrate` (target side) via `source.project_key_regexp` / `target.project_key_regexp` (#592); `sync-issues` reads the same top-level/`source` resolution extract uses. The deprecated `project_key` / `--project_key` still work (top-level only, no `source`/`target` override) but log a warning; `project_key_regexp` takes precedence if both are set. `sync-issues`'s deprecated `--project_key` is a repeatable literal-key list, not a single pattern — `regtest` has the same `--project_key_regexp` too (CLI-only, no config-file field). |
| `group_name_regexp` | `--group_name_regexp` | extract, migrate | every group | No | Regexp pattern of user group names to process, implicitly anchored (`^...$`) — a plain name matches only itself. Use it to migrate groups in slices on instances with a large number of groups. Overridable via `source.group_name_regexp` / `target.group_name_regexp` (#669). |
| `branch_regexp` | `--branch_regexp` | extract, migrate, transfer | every branch | No | Regexp pattern of branch names to process, implicitly anchored (`^...$`) — a plain name matches only itself. Settable independently for `extract` (source side) and `migrate` (target side); if `migrate` doesn't set it, it implicitly operates on whatever branches were actually extracted. The main branch is always included regardless of match. Overridable via `source.branch_regexp` / `target.branch_regexp` (#582). |
| `portfolio_key_regexp` | `--portfolio_key_regexp` | extract, migrate | every portfolio | No | Regexp pattern of portfolio keys to process, implicitly anchored (`^...$`), to handle a large instance's portfolios in slices. Mutually exclusive with `portfolio_name_regexp`. Overridable via `source.portfolio_key_regexp` (extract) / `target.portfolio_key_regexp` (migrate) (#666). |
| `portfolio_name_regexp` | `--portfolio_name_regexp` | extract, migrate | every portfolio | No | Regexp pattern of portfolio names to process, implicitly anchored (`^...$`), for when portfolio keys are not well normalized. Mutually exclusive with `portfolio_key_regexp`. Overridable via `source.portfolio_name_regexp` / `target.portfolio_name_regexp` (#666). |
| `permission_template_regexp` | `--permission_template_regexp` (alias `--pt_regexp`) | extract, migrate | every template | No | Regexp pattern of permission template names to process, implicitly anchored (`^...$`) — only matching templates (and their group/user permissions) are extracted / migrated, so large instances can move templates in slices. Overridable via `source.permission_template_regexp` / `target.permission_template_regexp`; `pt_regexp` is accepted as an alias key (#665). |
| `migrate_history` | `--migrate_history` | extract, migrate, transfer | `false` | No | **PoC.** Also migrate a bounded set of historical analysis snapshots (date + project-level measures only) per migrated branch (every branch, not just main — #625), backdated on SonarQube Cloud (#554). Accepts `true`/`on`/`yes`/`1` (case-insensitive). Overridable via `target.migrate_history`. CLI flag is a one-way override. |
| `history_max_points` | `--history_max_points` | extract, transfer | `0` (no cap) | No | Max historical snapshots migrated per branch (not per project — each migrated branch gets its own cap, so a project with N migrated branches can replay up to N × this many) when `migrate_history` is set (#554). Applied at extract time; `migrate` replays whatever was extracted, so the flag does not exist there. |
| `history_min_interval_days` | `--history_min_interval_days` | extract, transfer | `0` (no spacing rule) | No | Minimum spacing, in days, enforced between two migrated historical snapshots of the same branch when `migrate_history` is set (#554). Pass `0` for no spacing rule. Applied at extract time; `migrate` replays whatever was extracted, so the flag does not exist there. |
| `branch_analyzed_after` | `--branch_analyzed_after` | extract, migrate, transfer | (none — all branches) | No | Only select branches whose last analysis is on or after this `YYYY-MM-DD` date. The project's main branch is always selected regardless, even if it doesn't meet the date — the reports note when this force-inclusion happens. Warns if the date is more than 2 years (730 days) in the past. Overridable via `source.branch_analyzed_after` / `target.branch_analyzed_after` (each can differ, or explicitly clear the top-level value). On `transfer`, the CLI flag sets both sides at once; use the config file to give extract and migrate different cutoffs. Issue #583. |
| `max_issue_comments` | `--max_issue_comments` | migrate, transfer, sync-issues | `5` | No | Max most-recent source comments replayed onto each migrated issue/hotspot (max `20`). Reduces SonarQube Cloud API pressure on long comment threads (#571). Overridable via `target.max_issue_comments`. |

### `source` block — SonarQube Server side (`extract`, `transfer`)

| Parameter | CLI flag | Default | Required | Role |
|---|---|---|:--:|---|
| `source.url` | `--source_url` | — | ✅ | SonarQube Server base URL. |
| `source.token` | `--source_token` | — | ✅ | SonarQube Server user token (admin scope). |
| `source.extract_type` | `--extract_type` | `all` | No | Extract scope: `all` or the name of a specific extract task. |
| `source.concurrency` | `--concurrency` | top-level | No | Override top-level concurrency for extract calls. |
| `source.timeout` | `--timeout` | top-level | No | Override top-level timeout for extract calls. |
| `source.pem_file_path` | `--pem_file_path` | `null` | No | mTLS client-certificate PEM file. |
| `source.key_file_path` | `--key_file_path` | `null` | No | mTLS private key matching the PEM. |
| `source.cert_password` | `--cert_password` | `null` | No | mTLS certificate password, if any. |
| `source.insecure` | `--insecure` | `false` | No | Skip TLS certificate verification for the SonarQube Server connection — for a trusted internal server whose certificate is self-signed or not signed by a trusted CA. Leaves the connection open to man-in-the-middle interception; never use it against a public endpoint. #586 |
| `source.target_task` | `--target_task` | `null` | No | Stop extract at a specific task (dependencies still run). |
| `source.extract_id` | `--extract_id` | `null` | No | Reuse / resume an existing extract directory ID. |
| `source.group_name_regexp` | `--group_name_regexp` | top-level | No | Override top-level `group_name_regexp` for extract. Regexp pattern of user group names to extract, implicitly anchored (`^...$`). |
| `source.branch_regexp` | `--branch_regexp` | top-level | No | Override top-level `branch_regexp` for extract. Regexp pattern of branch names to extract, implicitly anchored (`^...$`). The main branch is always extracted regardless of match. |
| `source.exclude_branches` | `--exclude_branches` | top-level `exclude_branches` | No | Glob patterns (Go `filepath.Match`) for non-main branches to skip. Read by **both** `extract` and `migrate`, with one rule: `target.exclude_branches`, else `source.exclude_branches`, else the top-level `exclude_branches`. Extract applies migrate's per-project branch cap (max_number_of_branches) after the exclusions, so both commands must exclude the same branches. Setting `source` and `target` to different patterns is rejected. |
| `source.max_number_of_branches` | `--max_number_of_branches` | top-level `max_number_of_branches` | No | Override the top-level `max_number_of_branches` for extract. Resolved as `target.max_number_of_branches`, else `source.max_number_of_branches`, else top-level (#716). |
| `source.portfolio_key_regexp` | `--portfolio_key_regexp` | top-level | No | Override top-level `portfolio_key_regexp` for extract. A source pair (key or name) replaces the top-level pair as a whole. |
| `source.portfolio_name_regexp` | `--portfolio_name_regexp` | top-level | No | Override top-level `portfolio_name_regexp` for extract. |
| `source.permission_template_regexp` | `--permission_template_regexp` | top-level | No | Override top-level `permission_template_regexp` for extract. Regexp of permission template names to extract, implicitly anchored (`^...$`). |
| `source.branch_analyzed_after` | `--branch_analyzed_after` | top-level | No | Override the top-level `branch_analyzed_after` for extract only. An explicit empty string clears any top-level value (extract sees every branch even if migrate is filtered). |
| `source.enterprise_key`, `source.organization_key`, `source.edition` | — | `null` / `enterprise` | No | Provisional — accepted but ignored today; reserved for future SQC-to-SQC migration. |
| `source.run_id` | — | `null` | No | Ignored by `extract`; present for shape symmetry with `target`. |

### `target` block — SonarQube Cloud side (`migrate`, `reset`, `transfer`)

| Parameter | CLI flag | Default | Required | Role |
|---|---|---|:--:|---|
| `target.url` | `--target_url` | — | ✅ | SonarQube Cloud base URL (e.g. `https://sonarcloud.io/`). |
| `target.token` | `--target_token` | — | ✅ | SonarQube Cloud user token (enterprise + org admin scope). |
| `target.enterprise_key` | `--enterprise_key` | `null` | No¹ | SonarQube Cloud enterprise key. ¹Required for any enterprise-scoped endpoint (portfolios, org listings, etc.). |
| `target.edition` | `--edition` | `enterprise` | No | SonarQube Cloud edition: `enterprise`, `team`, or `foss`. |
| `target.concurrency` | `--concurrency` | top-level | No | Override top-level concurrency for migrate / reset calls. |
| `target.project_data_build_concurrency` | `--project_data_build_concurrency` | top-level | No | Override top-level `project_data_build_concurrency` for migrate calls. |
| `target.timeout` | `--timeout` | top-level | No | Override top-level timeout for migrate / reset calls. |
| `target.run_id` | `--run_id` | `null` | No | Resume an in-progress migrate run by ID. |
| `target.target_task` | `--target_task` | `null` | No | Stop migrate at a specific task (dependencies still run). |
| `target.default_organization` | `--default_organization` | `null` | No | SonarQube Cloud org applied to every project when `organizations.csv` has no per-row mapping. Ignored (with a WARN) when any row carries a `sonarcloud_org_key` (#281). Also read by `structure` and `predictive-report` (#566). |
| `target.project_key_pattern` | `--project_key_pattern` | `<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>` | No | Template for target project keys (#138). See [Project key renaming strategy](#project-key-renaming-strategy). |
| `target.exclude_branches` | `--exclude_branches` | top-level `exclude_branches` | No | Glob patterns (Go `filepath.Match`) for non-main branches to skip. The main branch is never excluded. Repeatable on the CLI. Read by both `extract` and `migrate` (see `source.exclude_branches`); it wins over `source.exclude_branches` and the top-level field. |
| `target.max_number_of_branches` | `--max_number_of_branches` | top-level `max_number_of_branches` | No | Override the top-level `max_number_of_branches` for migrate / transfer. Source and target must not set different non-zero values (#716). |
| `target.group_name_regexp` | `--group_name_regexp` | top-level | No | Override top-level `group_name_regexp` for migrate. Regexp pattern of user group names to migrate, implicitly anchored (`^...$`). Only groups that were actually extracted can be migrated. |
| `target.branch_regexp` | `--branch_regexp` | top-level | No | Override top-level `branch_regexp` for migrate. Regexp pattern of branch names to migrate, implicitly anchored (`^...$`). Only branches that were actually extracted can be migrated. The main branch is always migrated regardless of match. |
| `target.portfolio_key_regexp` | `--portfolio_key_regexp` | top-level | No | Override top-level `portfolio_key_regexp` for migrate. Only portfolios that were actually extracted can be migrated. |
| `target.portfolio_name_regexp` | `--portfolio_name_regexp` | top-level | No | Override top-level `portfolio_name_regexp` for migrate. |
| `target.permission_template_regexp` | `--permission_template_regexp` | top-level | No | Override top-level `permission_template_regexp` for migrate. Regexp of permission template names to migrate, implicitly anchored (`^...$`). |
| `target.branch_analyzed_after` | `--branch_analyzed_after` | top-level | No | Override the top-level `branch_analyzed_after` for migrate only. An explicit empty string clears any top-level value (migrate sees every branch even if extract was filtered). |
| `target.organization_key` | — | `null` | No | Provisional — accepted but ignored today. |
| `target.max_issue_comments` | `--max_issue_comments` | top-level | No | Override the top-level `max_issue_comments` for migrate / transfer / sync-issues calls. Ignored by reset, which replays no comments (#571). |

### CLI-only / global flags

These have no config-file field, except `--redact_logs` (`redact_logs`).

| Flag | Commands | Default | Role |
|---|---|---|---|
| `-c, --config <path>` | all | — | Path to the JSON configuration file. |
| `--debug` | all | off | Verbose request/response logging for troubleshooting. |
| `--redact_logs <true\|false>` | all | `true` | Mask personal data and source code in logs. Takes an explicit value: `--redact_logs false` or `--redact_logs=false`. See [Log redaction](#log-redaction---redact_logs). |
| `-h, --help` | all | — | Help for the command. |
| `-v, --version` | all | — | Print version and exit. |

---

## Top-level fields

All optional.

| Field | Default | Description |
|---|---|---|
| `concurrency` | `10` | Default max parallel HTTP calls. |
| `max_number_of_branches` | `10` | Max long-lived branches extracted and migrated per project (`0` = default, negative rejected). Branches over the limit are picked by priority: `main`/`master`/`develop`, then `release*`, then the rest, most recently analyzed first. Overridden by `source.max_number_of_branches` / `target.max_number_of_branches` (target wins; source and target must not set different non-zero values). Issue #716. |
| `project_data_build_concurrency` | `4` | Default max number of scanner reports built at once during project-data migration. |
| `timeout` | `60` | Default HTTP request timeout in seconds. Paginated reads by `extract` (and the extract step of `transfer` and `sync-issues`), and `migrate`'s project lookup and profile comparison, wait up to twice this; `migrate`'s issue and hotspot sync does not. |
| `export_directory` | `./migration-files` | Root directory for extract / migrate output. |
| `skip_issue_sync` | `false` | When `true` (or `"on"` / `"yes"` / `1`), skip the final per-issue and per-hotspot metadata sync that runs after project data is replayed. Defaults to `false` so the sync happens. Accepted aliases are case-insensitive. Issue #299. |
| `skip_project_data_migration` | `false` | When `true` (or `"on"` / `"yes"` / `1`), skip the entire project-data migration: the project-data import AND the trailing issue + hotspot sync. Useful when customers cut over to SonarQube Cloud by re-scanning rather than importing historical state. Implies `skip_issue_sync` — there's nothing to sync against. Same FlexibleBool aliases. Issue #303. |
| `objects` | every category | Array of object categories to `extract`/`migrate`: `settings`, `permission_templates` (`pt`), `quality_profiles` (`qp`), `quality_gates` (`qg`), `projects`, `portfolios`, `groups`, `license_profiles` (`lp`, accepted but not yet implemented — logs a warning and is otherwise ignored). Omit or leave empty to process everything (today's behavior). When set without `projects`, no project is created, extracted, or migrated — a setting that would otherwise need project-scope data (e.g. one SonarQube Cloud falsely reports as org-settable) is instead reported `Skipped`. Issue #536. |
| `project_key_regexp` | every project | Regexp pattern of project keys to `extract`/`migrate`/`sync-issues`, implicitly anchored (`^...$`) — a plain key matches only itself. On `extract`/`migrate` only applies when `projects` is selected via `objects` (or `objects` is unset). Mirrors `transfer`'s `--project_key_regexp` (#529), extended here to `extract`/`migrate` (#536) and `sync-issues` (#592). Also settable inside `source`/`target` (read by `extract`/`migrate`; `sync-issues` reads the same `extract` resolution). The deprecated `project_key` still works (top-level only) but logs a warning. `sync-issues`'s own deprecated `--project_key` CLI flag is a separate, repeatable literal-key list, not a config-file field. |
| `branch_regexp` | every branch | Regexp pattern of branch names to `extract`/`migrate`, implicitly anchored (`^...$`) — a plain name matches only itself. Settable independently for `extract` (source side) and `migrate` (target side) via `source.branch_regexp` / `target.branch_regexp`; if `migrate` doesn't set it, it implicitly operates on whatever branches were actually extracted, so a branch excluded at extract time can never be migrated. The project's main branch is always included regardless of match — a too-restrictive pattern can never drop it. Issue #582. |
| `migrate_history` | `false` | **Proof of concept.** When `true` (or `"on"` / `"yes"` / `1`), replay a bounded set of the source project's historical analyses — on every migrated branch, not just main (#625) — as separate, backdated points in each branch's analysis history on the target, on top of the regular current-snapshot import. Each historical point carries the project-level measures only — no files, no issues. Same FlexibleBool aliases. Can be overridden per command by `target.migrate_history`. See [TRANSFER.md](TRANSFER.md#project-history-migration---migrate_history--poc). Issue #554. |
| `history_max_points` | `0` (no cap) | Max historical snapshots migrated per branch (not per project — each migrated branch gets its own cap, so a project with N migrated branches can replay up to N × this many) when `migrate_history` is set. When a branch has more candidates than this after interval bounding, they are evenly resampled across that branch's whole history span. Issue #554. |
| `history_min_interval_days` | `0` (no spacing rule) | Minimum spacing, in days, enforced between two migrated historical snapshots of the same branch when `migrate_history` is set. `0` is a real value meaning "no spacing rule" and is distinct from leaving the key out. Issue #554. |
| `branch_analyzed_after` | (none — all branches) | Only select branches whose last analysis is on or after this `YYYY-MM-DD` date, during `extract`/`migrate`/`transfer`. The project's main branch is always selected regardless — if the filter would otherwise exclude every branch of a project, main is force-included and both the run log and the generated report note it. Logs a warning if the date is more than 2 years (730 days) in the past; an invalid format aborts the run. Can be overridden per command by `source.branch_analyzed_after` (extract) / `target.branch_analyzed_after` (migrate) — see those sections for the both-sides-on-`transfer` nuance. Issue #583. |
| `max_issue_comments` | `5` | Max most-recent source comments replayed onto each migrated issue/hotspot (max `20`). Reduces SonarQube Cloud API pressure on long comment threads. Can be overridden per command by `target.max_issue_comments`. Issue #571. |

`concurrency` and `timeout` can also be set inside `source` / `target` — those values override the top-level default for that command only.

The CLI flags `--skip_issue_sync` and `--skip_project_data_migration` on `migrate` / `transfer` are the one-way equivalents of the config fields — passing a flag forces the matching opt-out on regardless of the config-file value.

---

## `source` block — consumed by `extract`

| Field | Required | Description |
|---|---|---|
| `url` | ✅ | SonarQube Server base URL. |
| `token` | ✅ | SonarQube Server user token (admin scope). |
| `extract_type` | | `"all"` (default) or the name of a specific extract task. |
| `concurrency` | | Override top-level default. |
| `timeout` | | Override top-level default. |
| `pem_file_path` | | Client-side mTLS PEM file (optional). |
| `key_file_path` | | Client-side mTLS key file (optional). |
| `cert_password` | | Client-side mTLS password (optional). |
| `insecure` | | Skip TLS certificate verification for the SonarQube Server connection (optional, default `false`). For a trusted internal server with a self-signed certificate only. #586 |
| `target_task` | | Stop extract at a specific task (dependencies still run). |
| `extract_id` | | Reuse an existing extract directory ID instead of generating a new one — resume after a failure. |
| `branch_regexp` | | Override top-level default. Regexp pattern of branch names to extract, implicitly anchored (`^...$`). The main branch is always extracted regardless of match. |
| `branch_analyzed_after` | | Override the top-level `branch_analyzed_after` for extract only (`YYYY-MM-DD`). An explicit empty string here clears any top-level value, so extract sees every branch even if `migrate` is filtered. See [Top-level fields](#top-level-fields) for the full behavior. Issue #583. |
| `enterprise_key` / `organization_key` / `edition` | | Provisional — accepted but ignored today; reserved for future SQC-to-SQC migration. |

---

## `target` block — consumed by `migrate` / `reset`

| Field | Required | Description |
|---|---|---|
| `url` | ✅ | SonarQube Cloud base URL (typically `https://sonarcloud.io/`). |
| `token` | ✅ | SonarQube Cloud user token with enterprise + org admin scope. |
| `enterprise_key` | | SonarCloud enterprise key (required for any enterprise-scoped endpoint — portfolios, org listings, etc.). |
| `edition` | | `"enterprise"` (default), `"team"`, or `"foss"`. |
| `concurrency` | | Override top-level default. |
| `project_data_build_concurrency` | | Override top-level `project_data_build_concurrency` default. |
| `timeout` | | Override top-level default. |
| `run_id` | | Resume an in-progress migrate run by ID. |
| `target_task` | | Stop migrate at a specific task. |
| `default_organization` | | SonarCloud org applied to every project when `organizations.csv` has no per-row mapping. Ignored (with a WARN) when any row already carries a `sonarcloud_org_key`. CLI `--default_organization` wins. Also read by `structure` and `predictive-report` (#566). |
| `project_key_pattern` | | Template for target project keys, built from `<ORIGINAL_PROJECT_KEY>` and `<ORGANIZATION_KEY>`. Default `<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>`. CLI `--project_key_pattern` wins. See [Project key renaming strategy](#project-key-renaming-strategy). |
| `exclude_branches` | | Array of glob patterns (Go `filepath.Match` syntax) for non-main branches to skip, read by both `extract` and `migrate` in every config shape (extract applies the same per-project branch cap (default 10, configurable with `max_number_of_branches`), which runs after exclusions, so both must see the same patterns). In the command-sectioned shape, the outer value wins over `extract.exclude_branches` and `migrate.exclude_branches`. The main branch is never excluded regardless of patterns. Example: `["feature/*", "release/*"]`. |
| `max_number_of_branches` | | Override the top-level and `source` `max_number_of_branches` for migrate / transfer. Source and target must not set different non-zero values. Issue #716. |
| `branch_regexp` | | Override top-level default. Regexp pattern of branch names to migrate, implicitly anchored (`^...$`). Only branches that were actually extracted can be migrated. The main branch is always migrated regardless of match. |
| `branch_analyzed_after` | | Override the top-level `branch_analyzed_after` for migrate only (`YYYY-MM-DD`). An explicit empty string here clears any top-level value, so migrate sees every branch even if `extract` was filtered. On `transfer`, the single `--branch_analyzed_after` CLI flag sets `source.branch_analyzed_after` and `target.branch_analyzed_after` identically — unlike `--concurrency`/`--timeout`, there is no fallback from one side to the other, so giving the two phases genuinely different cutoffs requires the config file. See [Top-level fields](#top-level-fields). Issue #583. |
| `organization_key` | | Provisional — accepted but ignored today. |
| `max_issue_comments` | | Override the top-level `max_issue_comments` for migrate / transfer / sync-issues. Ignored by reset, which replays no comments. Issue #571. |

---

## Project key renaming strategy

When a project is migrated to SonarQube Cloud its key is rewritten according to
`target.project_key_pattern` (CLI: `--project_key_pattern`). The pattern is a template built from
two placeholders:

| Placeholder | Replaced with |
|---|---|
| `<ORIGINAL_PROJECT_KEY>` | the source project key (mandatory; `<PROJECT_KEY>` is accepted as an alias) |
| `<ORGANIZATION_KEY>` | the target SonarQube Cloud organization key |

**Default:** `<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>` — SonarQube Cloud's own convention, and the tool's
historical behavior. Leaving the field unset reproduces exactly what previous versions did.

### Examples

```text
<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>            →  myorg_my-project
ACME_CORP_<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>  →  ACME_CORP_myorg_my-project
<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>_migrated   →  myorg_my-project_migrated
ACME_CORP_<ORIGINAL_PROJECT_KEY>                     →  ACME_CORP_my-project
sqs_<ORIGINAL_PROJECT_KEY>_migrated                  →  sqs_my-project_migrated
<ORIGINAL_PROJECT_KEY>                               →  my-project          (keep unchanged)
```

### Validation rules

The pattern is validated before the migration starts; an invalid pattern aborts the run with a
clear error:

- It must contain `<ORIGINAL_PROJECT_KEY>` (a pattern with no placeholder is rejected).
- Only the two documented placeholders are allowed; any other `<…>` token is rejected.
- A pattern whose **only** placeholder is `<ORIGINAL_PROJECT_KEY>` is allowed in two forms: bare
  (`<ORIGINAL_PROJECT_KEY>`, i.e. keep the key unchanged) or with a **static prefix and/or postfix
  totalling at least 5 characters** (`acme_<ORIGINAL_PROJECT_KEY>` ✅,
  `MYCORP_<ORIGINAL_PROJECT_KEY>` ✅, `sqs_<ORIGINAL_PROJECT_KEY>_migrated` ✅,
  `AAA_<ORIGINAL_PROJECT_KEY>` ❌). A short generic affix is too collision-prone to allow.

### Organization-prefix collision guard

If the pattern does **not** include `<ORGANIZATION_KEY>` (so every project gets the same static prefix),
the tool checks that the prefix does not match an existing SonarQube Cloud organization key. A
match would make the renamed keys look organization-scoped while not being mapped through one, so
`migrate` aborts and asks you to disambiguate (for example by adding `<ORGANIZATION_KEY>`).

### Conflict & length reporting

Before keys are created the tool renders every target key and reports, in both the markdown and
PDF migration reports (an amber callout):

- **Collisions** — the same target key produced by more than one source project. Because SonarQube
  Cloud project keys are globally unique, colliding projects cannot all be created. This typically
  happens when a pattern without `<ORGANIZATION_KEY>` maps the same source key from two organizations.
- **Over-length keys** — any rendered key longer than the SonarQube limit of 400 characters, which
  the API would reject.

Permission-template and portfolio selection regexes are adapted automatically to whatever prefix
the chosen pattern produces, so they keep matching the renamed keys.

---

## Per-command CLI flags

CLI flags **override** the corresponding config field when both are set.

### `extract`

```bash
sonar-migration-tool extract --source_url <url> --source_token <token> [flags]
```

| Flag | Description |
|---|---|
| `-c, --config <path>` | Path to JSON configuration file. |
| `--source_url <url>` | SonarQube Server URL. (Legacy `--url` is still accepted but deprecated.) |
| `--source_token <token>` | SonarQube Server authentication token. (Legacy `--token` is still accepted but deprecated.) |
| `--export_directory <dir>` | Output directory (default `./migration-files`). |
| `--extract_type <name>` | Type of extract to run (default `all`). |
| `--extract_id <id>` | Resume a previous extraction. Finished tasks are kept; a task that was cut off runs again from the start. |
| `--target_task <task>` | Run a specific task (with its dependencies). |
| `--concurrency <n>` | Max concurrent requests. |
| `--timeout <s>` | Request timeout in seconds. A paginated request waits up to twice this. |
| `--skip_project_data_migration` | Skip the issue / source / SCM-blame extract (extracted by default). |
| `--skip_issue_sync` | Drop the per-issue / per-hotspot sync metadata from the extract (no `additionalFields=_all`, no per-hotspot detail). Pair with migrate-side `--skip_issue_sync`. #398. |
| `--objects <list>` | Comma-separated object categories to extract (`settings`, `permission_templates`/`pt`, `quality_profiles`/`qp`, `quality_gates`/`qg`, `projects`, `portfolios`, `groups`, `license_profiles`/`lp`). Omit to extract everything. #536. |
| `--project_key_regexp <pattern>` | Regexp of project keys to extract; only applies when `projects` is selected. A plain key matches only itself. #536, #592. The deprecated `--project_key` still works but logs a warning. |
| `--group_name_regexp <pattern>` | Regexp of user group names to extract, implicitly anchored (`^...$`). The built-in groups (`Anyone` and `sonar-users`) are always extracted, so every slice keeps their permissions; the members of `sonar-users` are listed only when the pattern matches it. When merging slices, a slice that excludes `sonar-users` leaves its earlier membership records intact. #669. |
| `--branch_regexp <pattern>` | Regexp of branch names to extract, implicitly anchored (`^...$`) — a plain name matches only itself. The main branch is always extracted regardless of match. #582. |
| `--permission_template_regexp <pattern>` (alias `--pt_regexp`) | Regexp of permission template names to extract, implicitly anchored (`^...$`). Extract templates in slices. #665. |
| `--branch_analyzed_after <date>` | Only select branches analyzed on or after this `YYYY-MM-DD` date. The project's main branch is always selected regardless. Omit to select all branches (default). #583. |
| `--exclude_branches <pattern>` | Glob pattern for non-main branches to skip during extract. Repeatable (pass multiple times for multiple patterns). Main branch is never excluded. Extract applies migrate's per-project branch cap (default 10, see `--max_number_of_branches`), and the cap runs after exclusions, so pass the same patterns to `extract` and `migrate` (a config file's `exclude_branches`, at the top level or in `source` or `target`, is read by both). The branches are still listed by `getBranches`; only their per-branch data (issues, hotspots, source, SCM, versions, history) is skipped. |
| `--max_number_of_branches <n>` | Max long-lived branches extracted per project (default 10, `0` = default, negative rejected). Same selection as `migrate`: `main`/`master`/`develop` first, then `release*`, then the rest, most recently analyzed first. |
| `--pem_file_path <path>` | mTLS PEM file. |
| `--key_file_path <path>` | mTLS key file. |
| `--cert_password <pw>` | mTLS password. |
| `--insecure` | Skip TLS certificate verification for the SonarQube Server connection. For a trusted internal server with a self-signed certificate only. #586 |

### `structure` / `mappings` / `predictive-report`

`structure` and `mappings` are deprecated: `extract` now runs both after a successful extract (#503). They still work. See [STRUCTURE-MAPPINGS-DEPRECATED.md](STRUCTURE-MAPPINGS-DEPRECATED.md).

```bash
sonar-migration-tool structure --config config.json
sonar-migration-tool mappings  --config config.json
sonar-migration-tool predictive-report --config config.json
```

| Flag | Description |
|---|---|
| `-c, --config <path>` | Path to JSON configuration file. |
| `--export_directory <dir>` | Override the config file's `export_directory`. |
| `--default_organization <key>` | `predictive-report` only. SonarQube Cloud org assumed for every project when `organizations.csv` has no mapping. Defaults to the config file's `target.default_organization`. Ignored (with a WARN) when any row already carries a `sonarcloud_org_key`. #566 |

`extract`, `structure` and `predictive-report` all honour `target.default_organization`, so a unified config that names a single target organization needs no manual edit of `organizations.csv`: `extract` (or `structure`) writes the key into every row, and `predictive-report` fills any row still blank before predicting. Neither contacts SonarQube Cloud to do it, so `predictive-report` still makes no Cloud API calls. #566

### `migrate`

```bash
sonar-migration-tool migrate --target_token <token> --enterprise_key <key> [flags]
```

| Flag | Description |
|---|---|
| `-c, --config <path>` | Path to JSON configuration file. |
| `--target_token <token>` | SonarQube Cloud authentication token. (Legacy `--token` is still accepted but deprecated.) |
| `--enterprise_key <key>` | SonarQube Cloud enterprise key. |
| `--target_url <url>` | SonarQube Cloud URL (default `https://sonarcloud.io/`). (Legacy `--url` is still accepted but deprecated.) |
| `--export_directory <dir>` | Directory containing the extract output. |
| `--edition <name>` | SonarQube Cloud license edition. |
| `--run_id <id>` | Resume a failed migration. |
| `--target_task <task>` | Run a specific migration task (with its dependencies). |
| `--skip_issue_sync` | Skip the final per-issue / per-hotspot metadata sync (#299). One-way: setting this on the CLI forces the sync off, overriding the `skip_issue_sync` config field. |
| `--skip_project_data_migration` | Skip the entire project-data migration: `importProjectData` plus the trailing sync pair. Implies `--skip_issue_sync`. One-way override of the `skip_project_data_migration` config field. Issue #303. |
| `--exclude_branches <pattern>` | Glob pattern for non-main branches to skip during project data import. Repeatable. Main branch is never excluded. |
| `--max_number_of_branches <n>` | Max long-lived branches migrated per project (default 10, `0` = default, negative rejected). Extract records the limit it used in `extract.json`: when this is unset, migrate uses that value; a larger value is rejected (the extra branches would have no extracted data) and a smaller one is honoured with a warning. |
| `--group_name_regexp <pattern>` | Regexp of user group names to migrate (creation and every group permission grant), implicitly anchored (`^...$`). The permissions of the built-in groups (`Anyone`, and `sonar-users` granted as `Members`) are migrated whatever the pattern. If not set, operates on whatever groups were actually extracted. #669. |
| `--branch_regexp <pattern>` | Regexp of branch names to migrate, implicitly anchored (`^...$`) — a plain name matches only itself. If not set, implicitly operates on whatever branches were actually extracted. The main branch is always migrated regardless of match. #582. |
| `--permission_template_regexp <pattern>` (alias `--pt_regexp`) | Regexp of permission template names to migrate, implicitly anchored (`^...$`). Migrate templates in slices. #665. |
| `--default_organization <key>` | SonarCloud org applied to every project when `organizations.csv` has no mapping defined. |
| `--project_key_pattern <pattern>` | Template for target project keys (`<ORIGINAL_PROJECT_KEY>` / `<ORGANIZATION_KEY>`). Default `<ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>`. See [Project key renaming strategy](#project-key-renaming-strategy). |
| `--concurrency <n>` | Max concurrent requests. |
| `--project_data_build_concurrency <n>` | Max number of scanner reports built at once during project-data migration (default `4`). Lower it if the migration runs out of memory on a large instance; raise it toward `--concurrency` if report building is the bottleneck. |
| `--objects <list>` | Comma-separated object categories to migrate (`settings`, `permission_templates`/`pt`, `quality_profiles`/`qp`, `quality_gates`/`qg`, `projects`, `portfolios`, `groups`, `license_profiles`/`lp`). Omit to migrate everything. When set without `projects`, no project is created or touched. #536. |
| `--force` | Also create the selected objects that nothing references, which `groups.csv` / `templates.csv` leave out. Requires an explicit `--objects` selection (exit 1 otherwise); supports `groups` and `permission_templates`/`pt`, other categories log a `WARN` and migrate as without it. `groups`: creates every group of the extract's group inventory missing from `groups.csv`, never the built-ins (`Anyone`, `sonar-users`, the default group), with no permissions or memberships; needs an extract made by this version, otherwise a `WARN` asks you to re-run `extract --objects groups`. `pt`: creates templates whose project key pattern matches no mapped project, with their own permissions, never as a default. `--group_name_regexp` / `--permission_template_regexp` still apply. The objects are added only when `organizations.csv` maps every organization to one SonarQube Cloud organization (always true with `--default_organization`); otherwise a `WARN` lists them. Existing objects are never overwritten; forced rows carry `forced_inclusion: true` in the task output. CLI only. #739. |
| `--project_key_regexp <pattern>` | Regexp of source project keys to migrate; only applies when `projects` is selected. Not to be confused with `--project_key_pattern` (the target-key rendering template). #536, #592. The deprecated `--project_key` still works but logs a warning. |
| `--branch_analyzed_after <date>` | Only select branches analyzed on or after this `YYYY-MM-DD` date. The project's main branch is always selected regardless. Omit to select all branches (default). #583. |

`--branch_regexp` can be set independently on `extract` and `migrate` — extract every branch once and decide later which to migrate, or extract only the branches you already know you want:

```bash
# Extract every branch, but only migrate main/master/develop/release branches
sonar-migration-tool extract
sonar-migration-tool migrate --branch_regexp "(master|main|develop|release.*)"
```

### `reset`

```bash
sonar-migration-tool reset [token] [enterprise_key] --export_directory <dir>
```

Same flag set as `migrate`. Destructive — see the [README's Reset section](../README.md#reset).

### `transfer`

`transfer` reads the same unified shape as `extract` / `migrate` — both
`source` and `target` blocks plus the shared top-level defaults. The
project key is supplied on the CLI; everything else (credentials,
mTLS, timeouts, concurrency, export directory) can live in the config
file.

```jsonc
{
  "concurrency": 25,
  "timeout": 60,
  "export_directory": "./migration-files",
  "source": { "url": "https://...", "token": "sqp_xxx",
              "pem_file_path": "...", "key_file_path": "...", "cert_password": "..." },
  "target": { "url": "https://sonarcloud.io/", "token": "squ_xxx",
              "default_organization": "my-sqc-org",
              "enterprise_key": "my-enterprise" }
}
```

| Flag | Config key | Description |
|---|---|---|
| `-c, --config <path>` | — | Path to JSON configuration file. |
| `--source_url <url>` | `source.url` | SonarQube Server URL. |
| `--source_token <token>` | `source.token` | SonarQube Server token. |
| `--project_key_regexp <pattern>` | `project_key_regexp` | Regexp pattern of the project key to transfer (required; transfer is project-scoped by design). The deprecated `--project_key` / `project_key` still work but log a warning. |
| `--target_url <url>` | `target.url` | SonarQube Cloud URL. |
| `--target_token <token>` | `target.token` | SonarQube Cloud token. |
| `--default_organization <key>` | `target.default_organization` | SonarQube Cloud organization key. |
| `--project_key_pattern <pattern>` | `target.project_key_pattern` | Template for target project keys. See [Project key renaming strategy](#project-key-renaming-strategy). |
| `--enterprise_key <key>` | `target.enterprise_key` | SonarQube Cloud enterprise key (defaults to `--default_organization`). |
| `--export_dir <dir>` | `export_directory` | Working directory (default `./migration-files/`). |
| `--concurrency <n>` | `concurrency` | Max concurrent HTTP requests. |
| `--timeout <s>` | `timeout` | HTTP request timeout in seconds. Paginated reads from SonarQube Server (the extract step), and the migrate step's project lookup and profile comparison, wait up to twice this. |
| `--pem_file_path <path>` | `source.pem_file_path` | Client mTLS PEM file. |
| `--key_file_path <path>` | `source.key_file_path` | Client mTLS key file. |
| `--cert_password <pw>` | `source.cert_password` | Client mTLS password. |
| `--insecure` | `source.insecure` | Skip TLS certificate verification for the source SonarQube Server connection. For a trusted internal server with a self-signed certificate only. #586 |
| `--skip_issue_sync` | top-level `skip_issue_sync` | Skip the final per-issue / per-hotspot metadata sync (#299). |
| `--skip_project_data_migration` | top-level `skip_project_data_migration` | Skip the entire project-data migration (importProjectData + trailing syncs). #303. |
| `--exclude_branches <pattern>` | `target.exclude_branches` | Glob pattern for non-main branches to skip during project data import. Repeatable. Main branch is never excluded. |
| `--max_number_of_branches <n>` | `target.max_number_of_branches` | Max long-lived branches migrated per project (default 10, `0` = default, negative rejected). Same value and selection as `extract`. |
| `--branch_regexp <pattern>` | `branch_regexp` | Regexp of branch names to extract/migrate, implicitly anchored (`^...$`) — a plain name matches only itself. Applies to both phases of the transfer. The main branch is always included regardless of match. #582. |
| `--branch_analyzed_after <date>` | `source.branch_analyzed_after` + `target.branch_analyzed_after` | Only select branches analyzed on or after this `YYYY-MM-DD` date, applied to both phases at once. The project's main branch is always selected regardless. Use the config file's `source`/`target` sections to give the two phases different cutoffs. #583. |

CLI flags always override the corresponding config-file value.

### `wizard` / `gui`

> **⚠️ Experimental:** The `gui` command is experimental. It may change between releases and can have rough edges. For production migrations, prefer the CLI commands.

| Flag | Description |
|---|---|
| `--export_directory <dir>` | Working directory (default `./migration-files`). |
| `--addr <host:port>` | (`gui` only) HTTP bind address (default `localhost:0`). |
| `--no-browser` | (`gui` only) Don't open the browser automatically. |

### Global flags

Available on every command:

| Flag | Description |
|---|---|
| `--debug` | Verbose request/response logging. |
| `--redact_logs <true\|false>` | Mask personal data and source code in logs (default `true`). |
| `-h, --help` | Help for the command. |
| `-v, --version` | Print version and exit. |

---

## SonarQube Cloud API rate limiting handling

The `migrate` step is highly API-intensive, and the production SonarQube Cloud platform
protects its API with rate limiting. A large migration will likely hit that limit. The tool
handles this automatically — there is nothing to configure — by retrying throttled requests
with backoff and pausing affected work until the limit clears. This section documents what it
does and what you will see in the logs.

### What gets retried

| Outcome | Retried? |
|---|---|
| `429 Too Many Requests` | Yes |
| `500`, `502`, `503`, `504` | Yes |
| Network / connection errors | Yes |
| Other `4xx` (e.g. `400`, `401`, `403`, `404`) | No — these indicate a caller mistake and fail immediately |

One exception: in a paginated fetch, a `500`, `502`, `503` or `504` that took 5 s or more, counted
from when the request was sent, is not retried at the same size. The tool carries on with that
fetch at a smaller page size instead, and at 50, the smallest, tries it up to three times in all — see [HTTP 504 Gateway Timeout on large pages](TROUBLESHOOTING.md#http-504-gateway-timeout-on-large-pages).

### Backoff schedules

The wait between attempts depends on why the request failed. Every wait also gets up to
**+50 % random jitter** added, so concurrent workers don't retry in lockstep.

| Trigger | Waits between attempts | Retries |
|---|---|---|
| `5xx` / network error | 100 ms, 200 ms, 400 ms | 3 |
| SonarQube Cloud `429` (application rate limit) | 5 s, 15 s, 30 s, 60 s, 120 s, 300 s | 6 |
| Cloudflare / unclassified `429` | 2 s | 1 (fail fast) |

A `429` may carry a `Retry-After` header; when present, the tool honors it (using the larger of
the header value and the scheduled wait), capped at **300 s** to guard against a misconfigured
proxy asking for an unreasonable delay.

For a sustained SonarQube Cloud rate limit, the worst-case pause for a single request before it
gives up is the sum of its schedule — roughly **8.8 minutes** (plus jitter). When a request
exhausts its schedule still seeing `429`, that request fails and the error is reported; the tool
does not abort the whole migration.

### Classification and coordinated pausing

Each `429` is classified by its body and headers as one of:

- **SonarQube Cloud rate limit** — the documented application limit (JSON error envelope). Uses
  the long schedule above.
- **Cloudflare rate limit** — identified by Cloudflare headers (`CF-Ray`, `CF-Mitigated`,
  `Server: cloudflare`) or its branded HTML error page. Fails fast, since this often needs
  operator attention rather than waiting.
- **Unknown 429** — anything else; surfaced in the report for review.

When a SonarQube Cloud rate limit is hit, a **shared gate** makes all concurrent workers pause on
the same window rather than each independently hammering an already-exhausted quota.

### What you'll see in the logs

When rate limiting is encountered, the tool logs the pause and, once a throttled request gets
through, logs that the migration has resumed:

```
WARN  API rate limiting hit — pausing requests and retrying with backoff  kind=sqc-rate-limit retryAfter=… waitChosen=…
INFO  API rate limiting cleared — migration resuming  pausedFor=… retries=…
```

These two lines are emitted **once per rate-limiting episode** — a burst of many throttled
requests produces a single pause/resume pair, not one line per request. Individual retries are
also logged at `WARN` as `retrying request` (with `attempt`/`maxAttempts`), and the first hit of
each kind logs a one-time `rate limiting detected` line including a snippet of the response body.

### Report artifact

If any `429` was observed during a run, the tool writes a `rate_limit_events.json` artifact into
the run directory (counts per kind, cumulative and longest pause, and a snapshot of the first
event of each kind). Clean runs produce no artifact.

The PDF migration report stays quiet about rate limiting that was handled gracefully — if the
tool paused and resumed without failing any task, there is **no banner**, regardless of how long
it paused. An amber rate-limit notice is shown only when rate limiting was *not* worked around:

- a task failed with `429` as its terminal status (re-run with `--run-id` to resume), or
- a non-standard `429` (Cloudflare / WAF / unclassified) was seen, which may need operator
  action even if it resolved on its own.

---

## HTTP User-Agent

Every API call the tool makes to SonarQube Server or SonarQube Cloud is sent with a fixed
`User-Agent: sonar-migration-tool` header, instead of Go's default (`Go-http-client/1.1` or
`/2.0`). This makes the tool's traffic easy to pick out from other API clients in
server-side/audit logs when diagnosing a migration. The header is not configurable.

When `--debug` is enabled, the request headers logged for each call include this `User-Agent`
value alongside the (redacted) `Authorization` header.

---

## Log redaction (`--redact_logs`)

Logs can end up in tickets, CI output and support bundles, so by default the tool masks personal data and source code in everything it logs, including the `--debug` request/response payload dumps. Redaction is **on by default**.

**What is redacted**

- Values logged under the keys `user`, `userName`, `email`, `login`, `author`, `scmAuthor`, `assignee` and `code`.
- Source code fetched from `/api/sources/raw`: the body is replaced by a size placeholder such as `<redacted source code, 1234 bytes>`.
- SCM authors from `/api/sources/scm`.
- Users and assignee changes in issue changelogs.
- Display names of users (the `name` of any object that has a `login`), plus `externalIdentity`, `submitterLogin` and `noteLogin`.
- Issue and hotspot comments (`markdown`, `htmlText`, `htmlComment`, `comment`): replaced by a size placeholder such as `<redacted comment, 42 bytes>`.
- Form-encoded request bodies (`--debug`): `login`, `user` and the other sensitive fields are masked, comment `text` / `markdown_note` become a size placeholder, and URL-encoded (`%40`) e-mail addresses in any other field are masked.
- Home-directory user names (`/Users/jdoe/...` becomes `/Users/***/...`) and ALM integration identifiers (`Client Id`, `App Id`, `Workspace Id`, Azure DevOps organization).
- E-mail addresses appearing in free text (messages, URLs, header values).

**Masking rules.** About one third of the characters are kept, at most 3, followed by `***`; e-mail addresses apply this rule to the local part and keep the domain:

| Original | Logged as |
|---|---|
| `johnd` | `jo***` |
| `Jane Doe` | `jan***` |
| `70779906+john-doe-sonarsource@users.noreply.github.com` | `***joh***@users.noreply.github.com` |

**Disabling it**

```bash
sonar-migration-tool extract --config config.json --redact_logs false   # or --redact_logs=false
```

```json
{ "redact_logs": false }
```

The config field accepts a JSON boolean or a string (`"false"`, `"off"`, `"no"`, `"0"`). Precedence: explicit `--redact_logs` flag, then the config file, then the default (`true`). Any other value is rejected with exit code 1. The config field is read from the top level of the file, for every command that takes `--config`.

Only **logs** are redacted. Extracted data, migrated data and generated artifacts (CSV, JSON and PDF files, the export directory) are never altered.

---

## Legacy config shapes

Three older shapes still parse so existing configs keep working. Prefer the unified shape for new setups.

**Flat shape (extract or migrate):**

```jsonc
{ "url": "...", "token": "...", "enterprise_key": "...", "export_directory": "./files" }
```

**Split-by-command shape:**

```jsonc
{
  "extract": { "url": "...", "token": "..." },
  "migrate": { "token": "...", "enterprise_key": "..." }
}
```

**Side-sectioned shape:**

```jsonc
{
  "sonarqube":  { "url": "...", "token": "..." },
  "sonarcloud": { "token": "...", "organization": "..." }
}
```

---

## Security tips

- **Never commit tokens.** Add config files containing real tokens to `.gitignore`.
- **Restrict permissions:** `chmod 600 config.json`.
- **Inject tokens from the environment:** generate the JSON config from a shell script that reads `$SQS_TOKEN` / `$SQC_TOKEN` at run time, and delete the rendered file after the migration.
- **Audit trail:** `migrate` writes a `requests.log` capturing every API call. Review it after a run, especially if errors occurred.
