# Migration Capabilities
<!-- updated: 2026-06-04_12:00:00 -->

This document describes everything the **sonar-migration-tool** migrates (and will migrate) when moving from SonarQube Server to SonarQube Cloud. It covers both the current capabilities and the planned roadmap features derived from [CloudVoyager](https://github.com/sonar-solutions/cloudvoyager) parity specifications.

---

## Current Capabilities (Implemented)
<!-- updated: 2026-07-27_23:05:00 -->

The following entities are fully migrated today:

| Entity | Description |
|--------|-------------|
| **Projects** | Project creation and configuration in SonarQube Cloud |
| **Quality Gates** | Quality gate definitions and conditions |
| **Quality Profiles** | Quality profile definitions (XML backup/restore) |
| **Groups** | User groups and membership |
| **Permissions** | Project-level and global permissions |
| **Permission Templates** | Reusable permission template definitions |
| **Portfolios** | Portfolio structure and project assignments |
| **Project Data** | Optional protobuf report injection for historical analysis data |

### Languages SonarQube Cloud does not support
<!-- updated: 2026-07-27_23:16:00 -->

SonarQube Server can analyze languages SonarQube Cloud cannot — anything
contributed by a 3rd-party (non-SonarSource) plugin has no Cloud analyzer and
therefore no quality profile there. Such files **cannot** be migrated: the
Compute Engine rejects any analysis report containing a file whose language has
no matching quality profile, and it rejects the report as a whole.

`transfer` detects this before submitting and, by default, excludes only those
files so that every other file, issue, measure and branch still migrates; the
project is then reported as a **Partial Migration** naming the languages and the
file count. `--unsupported_languages=skip` declines to migrate the project's
data at all. See
[TRANSFER.md](TRANSFER.md#unsupported-programming-languages---unsupported_languages)
and the troubleshooting entry
[Project migrated but has no issues and no branches](TROUBLESHOOTING.md#project-migrated-but-has-no-issues-and-no-branches).
Issue #474.

---

## Planned Capabilities (Roadmap)
<!-- updated: 2026-06-04_12:00:00 -->

The following capabilities are specified and planned for implementation, organized by priority phase.

### Phase 1: Core Data Migration (P0 -- Critical)
<!-- updated: 2026-06-04_12:00:00 -->

These close the fundamental gap between the current tool and full CloudVoyager parity. Without these, the tool cannot perform a complete, lossless migration.

#### Scanner Protocol Engine (SPEC-001)

The foundational subsystem that enables historical data injection into SonarQube Cloud **without requiring a real SonarScanner analysis**. It reconstructs the proprietary binary protobuf ZIP archive format that SonarQube Cloud's Compute Engine (CE) accepts for analysis results.

**What it migrates:**
- Programmatically generates scanner report archives (`.pb` protobuf + `.txt` files in ZIP format)
- Enables injection of issues, measures, source code, SCM blame data, and other artifacts directly into SonarQube Cloud's CE pipeline
- Every other data migration capability depends on this engine

#### Issues (SPEC-002)

Full migration of all code analysis issues from SonarQube Server to SonarQube Cloud.

**What it migrates:**
- All issue types: bugs, vulnerabilities, code smells, and security issues
- Issue severity levels
- Issue rule associations
- Issue locations (file, line, text range)
- Issue creation dates (preserved via changeset backdating)
- Issue flow locations (secondary locations and data flows)
- Issue messages and descriptions

#### Security Hotspots (SPEC-003)
<!-- updated: 2026-07-27_23:55:00 -->

Migration of the security-sensitive code locations that required manual review on SonarQube Server.

**SonarQube Cloud dropped Security Hotspots as a distinct finding kind on 2026-07-01.** The former
hotspot rules were converted in place into ordinary issue rules — mostly `VULNERABILITY`, sometimes
`CODE_SMELL` — each with a clean-code attribute, SECURITY impacts and SonarSource's own system tag
`former-hotspot`. SonarQube Server (the source) still has hotspots, so the tool extracts them as
hotspots and lands them on the target as ordinary issues, tagged `sqs-hotspot` — see
[GitHub issue #423](https://github.com/SonarSource/sonar-migration-tool/issues/423) and
[HOTSPOTS-AS-ISSUES.md](HOTSPOTS-AS-ISSUES.md).

**What it migrates:**
- All security hotspot records, emitted as native protobuf `Issue` messages naming the rule
- Hotspot rule associations
- Hotspot locations (file, line, text range)
- Hotspot creation dates (preserved via changeset backdating)
- The `sqs-hotspot` issue tag on every hotspot the metadata sync works on (see below), applied during
  metadata sync — the migration tool's own marker for "this was a Security Hotspot on SonarQube
  Server", distinct from SonarSource's `former-hotspot` tag, which marks the converted *rule* rather
  than the finding. A `TO_REVIEW` hotspot the sync does not select (see below) is migrated as an
  issue but carries no `sqs-hotspot` tag

**What it deliberately does not set:**
- No finding **type**, clean-code attribute or impact. The native `Issue` protobuf has no type field
  at all; the Compute Engine derives the finding kind from the rule, exactly as a real scanner
  analysis does. Cloud therefore classifies each migrated hotspot per its own converted rule.
- No **severity override**. `vulnerabilityProbability` is extracted for reporting only; it is no
  longer squashed into `overriddenSeverity` (a value the rule would never itself raise), so Cloud
  applies the converted rule's own impact severity.

**Not migratable:** hotspots on rules SonarQube Cloud retired outright rather than converting
(`status: REMOVED` — verified on `python:S4823` and `python:S4784`). Those rules do not exist on the
target. Hotspot-derived issues now pass through the same inactive-rule filter as native issues, so
these findings are dropped and counted instead of naming an unactivated rule and aborting the whole
report in the CE.

#### Source Code & SCM Data (SPEC-004)

Migration of source code snapshots and version control blame data.

**What it migrates:**
- Source code file contents (as they existed at analysis time)
- SCM blame/changeset data (author, revision, date per line)
- Syntax highlighting (token colors in the Code view), reconstructed from
  `/api/sources/lines` into `syntax-highlightings-<ref>.pb` — see
  [GitHub issue #420](https://github.com/SonarSource/sonar-migration-tool/issues/420)
- Line hashes for duplicate detection
- File-level metadata (language, encoding)
- Changeset backdating to preserve accurate issue creation dates within SonarQube Cloud

#### Measures & Metrics (SPEC-005)

Migration of project-level and component-level quality measures.

**What it migrates:**
- Code coverage metrics (line coverage, branch coverage, conditions)
- Complexity metrics (cyclomatic complexity, cognitive complexity)
- Size metrics (lines of code, statements, functions, classes, files)
- Duplication metrics (duplicated lines, duplicated blocks, duplicated files)
- Issue count metrics (bugs, vulnerabilities, code smells per severity)
- Maintainability, reliability, and security ratings
- Technical debt (remediation effort)
- New code period metrics — for previous-version new code, and for a specific-analysis new code whose baseline analysis is still available (set to previous version, rated Near Full Migration), two analyses are migrated per branch (a backdated baseline plus the latest); without that baseline a specific analysis falls back to the org default (#696)

### Phase 2: Scale, Reliability & Version Compatibility (P0/P1)
<!-- updated: 2026-10-16_00:15:10 -->

These handle edge cases, scale challenges, and cross-version compatibility that CloudVoyager solved through production experience.

#### Large-Scale Issue Handling (SPEC-006)

Automatic handling of projects with more than 10,000 issues, which hit SonarQube Server's Elasticsearch pagination limit.

**What it enables:**
- Date-window bisection algorithm ("search slicing") to extract all issues regardless of count
- Recursive subdivision of date ranges until each window returns under the result ceiling (10,000, unchanged by a page-size fallback)
- Adaptive page size: a paginated read that fails with HTTP 500, 502, 503 or 504 carries on at a smaller page size (500 → 200 → 100 → 50), remembered per endpoint, with no configuration — see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#http-504-gateway-timeout-on-large-pages)
- Facet slicing (issue type, severity, then rule, directory and file) as a fallback when a single creation second is itself still over the ceiling — see [TROUBLESHOOTING.md](TROUBLESHOOTING.md#a-project-migrated-with-exactly-10000-issues) ([#630](https://github.com/SonarSource/sonar-migration-tool/issues/630))
- Transparent large-scale extraction for both issues and hotspots
- Deduplication of results across overlapping date windows

#### Issue Metadata Synchronization (SPEC-008)
<!-- updated: 2026-07-27_22:37:13 -->

After issues are uploaded via scanner reports, this phase matches each SonarQube Cloud issue back to its Server counterpart and replicates the original lifecycle metadata.

**What it migrates:**
- **Issue statuses**: OPEN, CONFIRMED, FALSE_POSITIVE, WONTFIX, ACCEPTED, RESOLVED, CLOSED
- **Issue comments**: the most recent `max_issue_comments` comments (default `5`, max `20`) with
  original author attribution (`[Migrated from SonarQube Server - @author]`). Older comments beyond
  the cap are not sent, to reduce `api/issues/add_comment` pressure on SonarQube Cloud (#571). The
  same cap applies to hotspot review comments, which are posted on the migrated issue.
- **Issue tags**: Custom tags applied by users, written as the union of the source issue's full tag list and the tags the Cloud issue already carries (`set_tags` replaces rather than merges, so the union is what preserves both sides)
- **Issue assignments**: User assignments mapped via `users.csv`
- Pre-filtering skips issues with no manual changes (60-80% of typical enterprise issues), dramatically reducing API calls. A user-added tag is itself a trigger, so an **OPEN** issue that only carries a custom tag is still synced — no status change is required.

**Prerequisite — the issue must exist on the target.** This phase can only write onto a Cloud counterpart that the replayed scanner report actually produced. If an issue was dropped at report-build time (its rule was not in the report's active-rule set) or by the Compute Engine (its rule does not exist in the target organization), there is nothing to tag or transition. Such issues are counted as `not_found` and reported at WARN, e.g.:

```
WARN syncIssueMetadata: triaged source issues without a unique Cloud counterpart —
     their status, comments and tags were NOT migrated
     project=... actionable=3 synced=2 ambiguous_line=0 not_found=1
```

#### Hotspot Metadata Synchronization (SPEC-009)
<!-- updated: 2026-07-27_23:55:00 -->

Equivalent to issue metadata sync but for security hotspots. Because SonarQube Cloud has had no
hotspots since 2026-07-01, this phase matches each source hotspot to the **issue** it became on the
target — via `/api/issues/search`, scoped server-side by rule, file and branch, then resolved by
line — and triages that issue. It works on the hotspots that have a review to carry over (#699):

- every hotspot that is **not `TO_REVIEW`** (`REVIEWED` with any resolution);
- with `fast_sync` **off** (the default), also every `TO_REVIEW` hotspot that has a **user comment**.
  Comments SonarQube wrote itself (no login) do not count;
- with `fast_sync` **on**, no `TO_REVIEW` hotspot, even a commented one.

A `TO_REVIEW` hotspot that is not selected is not visited at all: no lookup on the target, no tag, no
back-link. A project with nothing selected finishes without waiting for Cloud indexing or fetching a
single Cloud issue.

**Review-status mapping** (source hotspot → target issue):

| Source status | Source resolution | Target issue status | Transition |
|---------------|-------------------|---------------------|------------|
| `TO_REVIEW` | — | OPEN | *(none — Cloud default)* |
| `REVIEWED` | `SAFE` | FALSE_POSITIVE | `falsepositive` |
| `REVIEWED` | `FIXED` | ACCEPTED | `accept` |
| `REVIEWED` | `ACKNOWLEDGED` | ACCEPTED | `accept` |

No official SonarSource mapping for this conversion was published; the table above is the migration
tool's own documented choice. `ACKNOWLEDGED` is no longer downgraded to `SAFE` — that downgrade was
forced by Cloud's hotspot API having no ACKNOWLEDGED resolution, and the issue API can represent it,
so this is a fidelity gain over the previous hotspot-to-hotspot sync.

**What it migrates:**
- **Hotspot review statuses**, per the mapping above, applied with `/api/issues/do_transition`
- **Hotspot review comments**: comments from the review workflow, posted on the migrated issue with
  original author attribution
- **A back-link comment** to the original hotspot on the source server (its `security_hotspots` view)
- **The `sqs-hotspot` tag** on every hotspot the sync works on, plus the `metadata-synchronized`
  idempotency marker — appended to the Cloud issue's existing tags rather than replacing them, via
  `/api/issues/set_tags`

**Not migrated:** hotspot assignments. SonarQube Cloud exposes no hotspot-assign API and the
migrated issue is not assigned either, so reviewers must be reassigned manually.

#### User Mapping & Assignment (SPEC-010)

Maps SonarQube Server user identities to SonarQube Cloud user identities.

**What it migrates:**
- User login mappings via `users.csv` (SQ Server login → SC login)
- Issue assignee resolution across platforms
- Comment author attribution

#### Version-Specific Pipeline Architecture (SPEC-011)

Ensures correct migration across all SonarQube Server versions with version-specific extraction and encoding logic.

**What it supports:**
- Four version-specific pipelines for different SQ Server versions
- Version-aware API field extraction (fields differ between SQ 8.x, 9.x, 10.x)
- Automatic version detection and pipeline selection

#### Clean Code Attribute Mapping (SPEC-012)

Handles the mapping of Clean Code taxonomy attributes introduced in SonarQube 10.2+.

**What it migrates:**
- Clean Code attributes (INTENTIONAL, CONSISTENT, ADAPTABLE, RESPONSIBLE)
- Software quality impacts (MAINTAINABILITY, RELIABILITY, SECURITY)
- Impact severity levels (HIGH, MEDIUM, LOW)
- Backward-compatible mapping for pre-10.2 Server versions that lack these attributes

#### External Issues & Ad-Hoc Rules (SPEC-013)

Migration of issues from third-party analyzers and custom rules not in the standard SonarQube rule repository.

**What it migrates:**
- External issues (from tools like ESLint, Checkstyle, PMD, FindBugs, etc.)
- Ad-hoc rule definitions created for external issues
- External rule engine identifiers and metadata

### Phase 3: Performance & Workflow Enhancements (P1/P2)
<!-- updated: 2026-06-04_12:00:00 -->

Production-grade performance optimizations and advanced migration workflow features.

#### Parallel Sync & Worker Goroutines (SPEC-014)

High-concurrency parallel processing for all migration phases.

**What it enables:**
- Concurrent issue and hotspot metadata synchronization
- Worker pool architecture with configurable concurrency
- Per-worker semaphore-based rate limiting
- Round-robin work distribution for even load balancing

#### Auto-Tuning & Performance Optimization (SPEC-015)

Intelligent automatic configuration of concurrency settings based on the host machine's capabilities.

**What it enables:**
- CPU core and system memory detection (including container/cgroup awareness)
- Phase-specific concurrency tuning (extraction, sync, migration phases)
- Configuration precedence: CLI flags > config file > auto-tune > defaults
- Cross-platform support: macOS, Linux, Windows

#### Rate Limiting & API Resilience (SPEC-016)

Four-layer resilience system for handling API failures gracefully.

**What it enables:**
- **Layer 1**: Exponential backoff retry on 429/5xx errors (already implemented)
- **Layer 2**: Write request throttling to proactively avoid rate limits
- **Layer 3**: Human-readable connection error diagnostics (DNS, TLS, timeout, connection refused)
- **Layer 4**: CE task resilience with duplicate detection and automatic re-submission

#### Checkpoint & Resume System (SPEC-017)

Write-ahead journal with crash recovery for long-running migrations.

**What it enables:**
- Resumable migrations after interruptions (network failure, process crash, rate limits)
- Per-project checkpoint tracking
- Extraction result caching to avoid re-fetching data
- Strict resume mode for consistency validation

#### Multi-Organization Mapping (SPEC-018)

Support for migrating to multiple SonarQube Cloud organizations from a single SonarQube Server.

**What it enables:**
- Project-to-organization mapping rules
- Per-organization authentication tokens
- Enterprise key support for multi-org migrations
- Organization-level resource isolation (quality gates, profiles, groups)

#### CSV Entity Filtering & Dry-Run (SPEC-019)

Fine-grained control over which entities are included in or excluded from migration.

**What it enables:**
- CSV-based project inclusion/exclusion lists
- Dry-run mode to preview what would be migrated without making changes
- Entity filtering by project key patterns, tags, or custom criteria

#### Branch Migration Strategy (SPEC-020)
<!-- updated: 2026-06-05_19:20:00 -->

Migration of non-main branches and their associated analysis data.

**Status: Implemented.** Non-main branches migrate as **long-lived branches with full issue history** via SonarQube Cloud's "Create analysis" handshake (`POST {api-host}/analysis/analyses` → `analysisUuid` stamped into report `metadata.analysis_uuid`). All migrated branches are registered as long-lived so SonarQube Cloud's automatic pruning of short-lived branches (after ~30 days) never discards migrated history.

**What it migrates:**
- Per-branch issues, hotspots, and measures (each branch's full project data)
- All non-main branches as long-lived branches (short-lived/PR branches are not separately recreated; everything is migrated long-lived to preserve history)
- Configurable branch inclusion/exclusion patterns (`--exclude_branches`)
- Regexp pattern to select which branches are extracted/migrated by name (always anchored ^...$); the main branch is always included regardless of match. (`--branch_regexp`)
- Date-based branch selection (`--branch_analyzed_after <YYYY-MM-DD>`): only branches last analyzed on or after the given date are selected during `extract`/`migrate`/`transfer`; the project's main branch is always selected regardless, even if it doesn't meet the date (#583)
- Branches whose source is no longer retrievable on the server are skipped with a clear message
- Hard cap of **10 migrated branches per project** (#584): main/`master`/`develop` first, then `[Rr]elease.*` branches most-recently-analyzed first, then everything else most-recently-analyzed first. Dropped branches are named in the migration report. `extract` is unaffected.

### Phase 4: Verification, Reporting & User Experience (P1/P2/P3)
<!-- updated: 2026-06-04_12:00:00 -->

Post-migration validation, comprehensive reporting, and enhanced user interfaces.

#### Migration Verification Pipeline (SPEC-021)

Read-only comparison between SonarQube Server and SonarQube Cloud to validate migration completeness.

**What it verifies:**
- Project existence and configuration parity
- Issue count comparison (total, by severity, by type)
- Hotspot count comparison
- Quality gate and quality profile parity
- Group and permission parity
- Measure/metric comparison
- Per-project verification report with match percentages

#### Comprehensive Reporting Suite (SPEC-022)
<!-- updated: 2026-06-05_14:00:00 -->

Multi-format reporting system for migration documentation.

**Partially shipped.** A consolidated `migration_summary.{pdf,md}` plus machine-readable run
instrumentation (`run_meta.json`, `run_events.jsonl`) now ships from the migrate engine,
delivering a first cut of several SPEC-022 functional requirements. The remaining FRs (the
fully separate per-report formats, Quality Profile Diff, Server Info Reference, and the
level-segregated log files) are still unshipped.

**What it generates:**
- **Migration Report**: Per-project transfer status, issue/hotspot sync statistics, error details (JSON, Markdown, Text, PDF) — _planned (FR-1); the consolidated `migration_summary.{pdf,md}` covers part of this today._
- **Executive Summary (FR-2)**: High-level success rates, total counts, elapsed time, throughput (Markdown, PDF) — **PARTIALLY shipped** via `migration_summary.{pdf,md}` (overall status, branch/throughput totals, elapsed time) backed by `run_meta.json`.
- **Performance Report (FR-3)**: Per-stage timing breakdowns, concurrency utilization, rate limit impact (Markdown, PDF) — **PARTIALLY shipped**: per-phase/per-task timings are captured in `run_meta.json` and surfaced in `migration_summary.{pdf,md}`; concurrency-utilization and rate-limit-impact analysis are still unshipped.
- **Markdown output (FR-5)**: Human-readable Markdown rendering — **PARTIALLY shipped** via `migration_summary.md` (written alongside the PDF by `summary.GenerateReports`); per-report Markdown for the dedicated report types is still unshipped.
- **Quality Profile Diff Report**: Rule comparison between Server and Cloud per language — _not yet shipped._
- **Server Info Reference Export**: System info, plugin versions, global settings — _not yet shipped._
- **Structured Logging**: Per-run log directories with level-segregated log files — _not yet shipped as four separate per-level files; a tee slog handler currently mirrors all events into a single `run_events.jsonl` stream._

#### Sync Metadata Command (SPEC-024)

Standalone command to re-synchronize issue and hotspot metadata without re-uploading scanner reports.

**What it enables:**
- Re-sync after interrupted metadata synchronization (skip extraction/upload phases)
- Selective sync: skip issue sync, hotspot sync, or quality profile sync independently
- Post-migration metadata updates when issues are triaged in SQ Server during phased migrations
- Idempotent re-runs with comment deduplication

#### Configuration & Validation (SPEC-025)

Schema-driven configuration validation with standalone utility commands.

**What it enables:**
- Upfront validation of all configuration before any API calls
- `validate` command for offline config checking (CI/CD friendly)
- `test` command for connectivity verification to both SQ Server and SC
- Unknown field warnings with "did you mean?" suggestions
- Environment variable overrides for tokens and URLs

#### Desktop Application (SPEC-023)

Electron-based desktop application wrapping the CLI and browser GUI.

**What it provides:**
- Native desktop installer (`.dmg`, `.exe`, `.AppImage`)
- Guided wizard UI for all migration operations
- Encrypted token storage at rest
- Real-time progress tracking with ETA estimation
- Checkpoint/resume detection on startup
- Migration history browser (last 50 runs)
- Results/report file browser

---

## Migration Summary Table
<!-- updated: 2026-07-27_23:55:00 -->

| Data Type | Current Status | Target Status |
|-----------|---------------|---------------|
| Projects | Migrated | Migrated |
| Quality Gates | Migrated | Migrated |
| Quality Profiles | Migrated | Migrated (XML backup/restore) |
| Groups & Permissions | Migrated | Migrated |
| Permission Templates | Migrated | Migrated |
| Portfolios | Migrated | Migrated |
| Project Data | Optional | Full protobuf report injection |
| **Issues** | **Not migrated** | **Full migration with metadata sync** |
| **Security Hotspots** | **Not migrated** | **Migrated as ordinary issues, tagged `sqs-hotspot` (Cloud dropped hotspots 2026-07-01, #423)** |
| **Source Code** | **Not migrated** | **Migrated via scanner protocol** |
| **Syntax Highlighting** | **Not migrated** | **Migrated (token colors in Code view, #420)** |
| **SCM/Blame Data** | **Not migrated** | **Full changeset migration** |
| **Measures/Metrics** | **Not migrated** | **Full metric preservation** |
| **Clean Code Attributes** | **Not migrated** | **Mapped across versions** |
| **External Issues** | **Not migrated** | **Full migration with ad-hoc rules** |
| Issue Statuses | N/A | Synced (OPEN, CONFIRMED, FP, WONTFIX, etc.) |
| Issue Comments | N/A | Synced with author attribution |
| Issue Tags | N/A | Synced (full source tag list ∪ existing Cloud tags) |
| Issue Assignments | N/A | Mapped via users.csv |
| Hotspot Review Status | N/A | Synced onto the migrated issue (OPEN, FALSE_POSITIVE, ACCEPTED) |
| Hotspot Comments | N/A | Synced onto the migrated issue, plus a source back-link |
| Issue Creation Dates | N/A | Preserved via changeset backdating |
| Branch Data | N/A | Configurable branch migration |
| User Mappings | N/A | CSV-based identity mapping |

---

## How Migration Works (High-Level)
<!-- updated: 2026-07-27_23:55:00 -->

The migration pipeline follows this sequence:

```
1. Configuration & Validation
   └── Load config, validate schema, test connectivity

2. Organization Setup
   └── Create/map groups, permissions, quality gates, quality profiles, permission templates

3. Per-Project Migration (parallelized across projects)
   ├── a. Data Extraction (from SonarQube Server)
   │   ├── Issues (with date-window bisection for >10K)
   │   ├── Security Hotspots (TO_REVIEW + REVIEWED, with review comments;
   │   │     a failed query for one review status no longer discards the other)
   │   ├── Source Code & SCM Blame Data
   │   └── Measures & Metrics
   │
   ├── b. Scanner Report Construction
   │   ├── Build protobuf messages from extracted data
   │   ├── Backdate changesets to preserve creation dates
   │   └── Package into ZIP archive
   │
   ├── c. Report Upload
   │   ├── Submit ZIP to SonarQube Cloud CE
   │   └── Poll CE task until SUCCESS
   │
   └── d. Metadata Synchronization
       ├── Wait for SC Elasticsearch indexing
       ├── Match issues by composite key (rule + component + line)
       ├── Sync statuses, comments, tags, assignments
       └── Match each source hotspot to the issue it became on Cloud, then sync
           its review status + comments and tag it `sqs-hotspot`

4. Portfolio Migration
   └── Recreate portfolio structure and project assignments

5. Verification (optional)
   └── Read-only comparison of Server vs Cloud data

6. Reporting
   └── Generate migration, executive, and performance reports
```

---

## Version Compatibility
<!-- updated: 2026-06-04_12:00:00 -->

The tool supports migration from the following SonarQube Server versions:

| SQ Server Version | Support Level | Notes |
|-------------------|--------------|-------|
| 8.x | Planned | Legacy API format, no Clean Code attributes |
| 9.x | Planned | Intermediate API format |
| 10.0 - 10.1 | Planned | Pre-Clean Code taxonomy |
| 10.2+ | Planned | Full Clean Code attribute support |
| 2025.x | Planned | Latest format with IN_SANDBOX status handling |

Each version has a dedicated extraction/encoding pipeline to handle API differences.

---

## API Endpoints Used
<!-- updated: 2026-07-27_23:55:00 -->

### SonarQube Server (Source -- Read Only)
<!-- updated: 2026-09-02_12:28:13 -->

| Endpoint | Purpose |
|----------|---------|
| `/api/issues/search` | Extract issues with pagination |
| `/api/issues/changelog` | Fetch issue changelogs for pre-filtering |
| `/api/hotspots/search` | Extract security hotspots (queried once per review status: `TO_REVIEW`, `REVIEWED`) |
| `/api/hotspots/show` | Extract hotspot review comments and rule |
| `/api/sources/raw` | Extract source code |
| `/api/sources/lines` | Extract syntax highlighting (and source-text fallback) |
| `/api/sources/scm` | Extract SCM blame data |
| `/api/measures/component` | Extract project measures |
| `/api/project_analyses/search` | List a project's full historical analysis dates for `--migrate_history` (PoC, issue #554; `getProjectAnalysisHistory`, opt-in only; also used by `getNewCodeBaselines`, always on — issue #696) |
| `/api/measures/search_history` | Extract a project's measures as of one historical analysis date for `--migrate_history` (PoC, issue #554; `getProjectAnalysisHistory`, opt-in only — this endpoint was listed here as aspirational documentation before #554 implemented it; also called once per eligible branch by `getNewCodeBaselines`, always on — issue #696) |
| `/api/rules/search` | Extract rule definitions |
| `/api/qualityprofiles/search` | Extract quality profiles |
| `/api/qualitygates/list` | Extract quality gates |
| `/api/user_groups/search` | Extract groups |
| `/api/permissions/*` | Extract permissions |
| `/api/project_branches/list` | List branches |
| `/api/system/info` | Server version detection |
| `GET /api/alm_settings/get_binding` | Project DevOps platform binding (issue #122) |
| `GET /api/alm_settings/list` | Configured DevOps platform definitions |

### SonarQube Cloud (Target -- Read/Write)
<!-- updated: 2026-07-27_23:55:00 -->

| Endpoint | Purpose |
|----------|---------|
| `/api/ce/submit` | Submit scanner report ZIP |
| `/api/ce/task` | Poll CE task status |
| `/api/issues/search` | Fetch SC issues for matching — including the issues that former hotspots became |
| `/api/issues/do_transition` | Apply issue status transitions, including migrated hotspot review status |
| `/api/issues/add_comment` | Add migrated comments, including hotspot review comments and the source back-link |
| `/api/issues/set_tags` | Set issue tags, including `sqs-hotspot` and `metadata-synchronized` |
| `/api/issues/assign` | Assign issues to users |
| `/api/projects/create` | Create projects |
| `/api/qualitygates/*` | Create/configure quality gates |
| `/api/qualityprofiles/*` | Create/configure quality profiles |
| `/api/user_groups/*` | Create/manage groups |
| `/api/permissions/*` | Set permissions |
| `GET /api/alm_integration/show_bound_organization` | The DevOps organization a Cloud org is bound to (issue #122) |
| `GET /api/alm_integration/list_repositories` | Repositories bindable in that DevOps organization |
| `GET /api/navigation/component` | Resolve a Cloud project's internal id (not returned by `/api/projects/search`) |
| `POST {api-host}/dop-translation/project-bindings` | Create the project → repository binding |

**No longer called on the target:** `/api/hotspots/search`, `/api/hotspots/change_status` and
`/api/hotspots/add_comment`. SonarQube Cloud has had no Security Hotspots since 2026-07-01, so
`/api/hotspots/search` can never return a migrated finding and hotspot triage is applied through the
`/api/issues/*` endpoints above (#423).

---

## References
<!-- updated: 2026-06-04_12:00:00 -->

- Full roadmap and spec index: [roadmap/README.md](../roadmap/README.md)
- Individual specs: [roadmap/specs/](../roadmap/specs/)
- SonarQube documentation: https://docs.sonarsource.com/llms.txt
- CloudVoyager reference: https://github.com/sonar-solutions/cloudvoyager
