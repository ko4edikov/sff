# sff — fast Salesforce CLI

A native (Go) replacement for the daily-driver `sf` commands (`data query`,
`deploy`, `retrieve`, ...). Goal: eliminate the Node.js/oclif startup overhead
by shipping a single static binary.

## Why

Measured on this machine (`@salesforce/cli/2.139.6`, node v22, 35 plugins, 210 MB):

| Scenario | Time | What it includes |
|---|---|---|
| bare `node -e 0` | ~0.08 s | runtime only |
| `sf --version` / `--help` | ~2.5 s | + oclif plugin scan/load (no network, no command logic) |
| `sf data query` | ~4.5 s | + command module load (jsforce, ...) + network |
| raw REST query via `curl` | ~0.2 s | the actual work |

**~95% of a `sf data query` is pure JS/oclif overhead. Only ~0.2 s is real
work.** A Go equivalent should land around the curl time → **~15–20x faster**
on read commands.

## Install

**With Go** (any platform):

```sh
go install github.com/illiakochedykov/sff@latest   # → ~/go/bin/sff
```

**Without Go** — install script (Linux/macOS), grabs the prebuilt binary:

```sh
curl -fsSL https://raw.githubusercontent.com/illiakochedykov/sff/master/install.sh | sh
```

**Windows** — PowerShell install script (installs to `%LOCALAPPDATA%\sff` and
adds it to your user `PATH`; `SFF_VERSION`/`SFF_INSTALL_DIR` env overrides work
the same as on Linux/macOS):

```powershell
irm https://raw.githubusercontent.com/illiakochedykov/sff/master/install.ps1 | iex
```

**Manual** — download the archive for your OS/arch from the
[Releases](https://github.com/illiakochedykov/sff/releases) page (Windows ships a
`.zip`), unpack, and put `sff` on your `PATH`.

**Update** — `sff update` downloads the latest release, verifies its checksum and
replaces the running binary (`--check` only reports, `--version vX.Y.Z` pins a
release, `--force` reinstalls).

sff reads the credentials already stored by the official `sf` CLI, so once it's
on your `PATH` it works against every org you've authenticated with `sf`.

## Auth model (how sff reads credentials)

sff does **not** shell out to `sf` for tokens (too slow; secrets are also
redacted in newer `sf` versions). Instead it reads the same files `sf` uses:

- `~/.sfdx/<username>.json` — per-org auth: `accessToken`, `refreshToken`
  (both **encrypted**), `instanceUrl`, `loginUrl`, `clientId` (= `PlatformCLI`,
  the public OAuth client id used by sf).
- Encryption key: macOS Keychain (`service=sfdx`, `account=local`), Linux
  libsecret, or `~/.sfdx/key.json` on Windows (also the universal fallback).
- Default org: `~/.sf/config.json` (`target-org`) and `~/.sfdx/alias.json`.

Flow: read auth file → fetch AES key from keychain → decrypt `accessToken` →
on 401, refresh via `POST {loginUrl}/services/oauth2/token`
(`grant_type=refresh_token`, `client_id=PlatformCLI`).

## Reading sf's credentials (`sff org display`)

sff reuses the orgs you already authenticated with `sf` — no separate login. It
reads the files directly (never shells out to `sf`, which is slow and redacts
secrets in newer versions):

```sh
sff org list                 # all authenticated orgs (▸ marks the default)
sff org list --json
sff org list metadata-types -o pr-dev      # the org's metadata type catalog
sff org list metadata-types --refresh      # re-fetch (bypass the ~/.sff cache)
sff org display              # default org (~/.sf/config.json target-org)
sff org display pr-dev       # by alias (~/.sfdx/alias.json)
sff org display user@x.com   # by username
sff org display pr-dev --refresh   # refresh the access token first
sff org open                 # open the default org in your browser
sff org open pr-dev          # open a specific org (alias, username, or -o)
sff org open -p lightning/setup/SetupOneHome/home   # land on a specific page
sff org open --url-only      # print the frontdoor login URL instead of opening
sff whois 005000000000001/00D000000000001   # which org and user is this?
pbpaste | sff whois      # pick the IDs out of a copied Apex exception email
```

`sff org list` reads the auth files directly (no token decryption, no network),
so it's instant; it skips sf's `*.sandbox.json` tracking stubs.

`sff org open` refreshes the access token and opens a logged-in browser session
via `frontdoor.jsp` (analog of `sf org open`); `--url-only` prints the URL.

`sff whois` matches an org ID (`00D…`, 15 or 18 characters) to your stored
connections without network access, and looks up a user ID (`005…`) in that org.
A user ID on its own is looked up in the default org, or the one given with `-o`.
It exits 1 if any ID can't be resolved; `--json` is supported.

`sff org list metadata-types` calls the Metadata API `describeMetadata` (analog
of `sf org list metadata-types`) and prints each type's `directoryName`,
`suffix`, `metaFile`, `inFolder`, and `childXmlNames`. The result is cached in
`~/.sff/describe-<orgid>-v<api>.json` (the catalog changes rarely); `--refresh`
re-fetches. This catalog is what will drive correct `package.xml` building and
source-format decomposition.

Decryption details (verified against `@salesforce/cli` on macOS):

- Tokens in `~/.sfdx/<username>.json` are **AES-256-GCM**. Stored form is
  `<iv:12 hex chars><ciphertext hex>:<authTag:32 hex chars>`, where the 12-char
  IV string is used as 12 raw ASCII bytes (the GCM nonce).
- The 32-byte key is read from wherever sf stores it for the platform, used as
  ASCII bytes (not hex-decoded): the macOS Keychain (`security`, service=sfdx,
  account=local), Linux libsecret (`secret-tool lookup user local domain sfdx`),
  or — on Windows and as a universal fallback — the file `~/.sfdx/key.json`.
- On an expired token, refresh via `POST {loginUrl}/services/oauth2/token`
  (`grant_type=refresh_token`, `client_id` from the auth file). Currently the
  refreshed token is kept in memory only (sff does not write back to `~/.sfdx`).

A native browser login (`sff login`, OAuth web flow + PKCE on the public
`PlatformCLI` connected app) is deferred until after the read path is useful.

## Querying (`sff query`)

```sh
sff query "SELECT Id, Name FROM Account LIMIT 10"          # default org, table
sff query "SELECT Id FROM Contact" -o pr-dev               # pick org by alias
sff query "SELECT Id, Name FROM Profile LIMIT 1" --json    # sf-compatible JSON
sff query "SELECT Id, Name FROM Account" --csv             # CSV to stdout
sff query "SELECT Id, Name FROM Account" --csv -f acc.csv  # CSV to a file
sff query "SELECT Id, Name FROM Account" -f acc.parquet    # Parquet (implied by the extension)
sff query "SELECT Id, Name FROM ApexClass" -t              # Tooling API (sf data query -t)
```

Output formats: table (default), `--json`, `--csv`, `--parquet` (mutually exclusive). `-f x.parquet` implies `--parquet`.

Parquet is typed and zstd-compressed (one row group per page), so DuckDB/pandas/Spark read it directly (`SELECT * FROM 'acc.parquet'`). Root-object columns are typed from the object's describe (int/double/date/timestamp/boolean); relationship columns (`Owner.Name`) are typed from the JSON values (all-null → string; first page only with `--stream`). In `--stream` mode columns first seen after page one are omitted with a warning. Binary output needs `-f` or a pipe.
`-f/--out-file` writes the data to a file; the timing summary then goes to
stderr, so piped or saved output stays clean.

`--json` mirrors `sf data query --json` exactly — `{"status":0,"result":
{"records":[…],"totalSize":N,"done":true}}` — so sff is a drop-in replacement
in scripts that parse `.result.records`.

**Large results.** Extra pages are fetched in parallel through the Composite
Batch API (`-c/--concurrency`, default 10; Tooling queries paginate serially).
By default every format is **buffered**: all rows are fetched first, so columns and Parquet types come from the whole result. `--stream` switches JSON/CSV/Parquet to **streaming**: records are written page by page in
order, so memory stays flat and the first rows appear as soon as the first page
arrives — handy for big exports (`--csv -f big.csv`). The table needs every row
to align columns, so it is buffered. For streamed CSV the header comes from the
first page; a column that first appears on a later page (e.g. a relationship
that was null on all earlier rows) is omitted with a warning on stderr. If a
fetch fails mid-stream the output is partial and the error says so.

## Retrieving metadata (`sff retrieve`)

Retrieves metadata via the Metadata API (SOAP), selected by `-m Type:Name`
specifiers (sff builds the `package.xml`) or an existing manifest. By default
the result is **converted to source format** and merged into the sfdx project,
like `sf project retrieve start`; `--metadata-format` keeps the raw
metadata-format files instead.

```sh
sff retrieve -m ApexClass:MyClass                    # → source format into the project
sff retrieve -m ApexClass -m LWC:myCmp -o pr-dev      # multiple; bare type = wildcard *
sff retrieve -x manifest/package.xml                  # from an existing manifest
sff retrieve -m ApexClass:MyClass --metadata-format -d ./mdapi   # raw metadata-format unzip
```

Notes:
- A bare `-m ApexClass` retrieves all members (`*`). `Type:Name` retrieves one;
  names may use `*`/`?` patterns (`-m 'CustomObject:EUR_*'`, expanded via
  `listMetadata`) and comma lists (`-m permissionset:Admin,Standard`).
- **Source format** (default): the project is found by searching up from the
  current directory (override with `--project-dir`). Existing files are
  overwritten in place; new ones land under the default package directory's
  `main/default` tree. Classification is driven by the org's `describeMetadata`
  catalog (`metaFile`/`suffix`): content types (Apex, LWC, Aura) copy verbatim;
  XML-only types (PermissionSet, Tab, CustomMetadata, …) get the `-meta.xml`
  suffix and are re-serialized to match sf (LF endings, empty tags expanded).
- **Decomposition**: `CustomObject` (and `CustomObjectTranslation`, `Bot`) are
  split into source files (`objects/Account/fields/X__c.field-meta.xml`, etc.) —
  byte-for-byte identical to `sf project convert mdapi`. The rules live in a
  vendored `decomposition.json` (embedded via `go:embed`), since these
  source-format conventions aren't reported by `describeMetadata`.
- **StaticResource**: the `.resource` binary is renamed to its real extension
  from the meta's `contentType` (e.g. `Foo.resource` → `Foo.png`/`.js`/`.bin`),
  and archive resources (`application/zip`/`x-zip-compressed`/`jar`) are expanded
  into a `Foo/` directory — matching sf's `mime`-based mapping byte-for-byte.
- Friendly aliases: `apex`→`ApexClass`, `lwc`→`LightningComponentBundle`,
  `aura`→`AuraDefinitionBundle`. Other types pass through verbatim.
- Components from **managed packages** must be requested with their namespace
  (e.g. `clm__Foo`); a bare name returns only `package.xml`.
- Transport is hand-rolled SOAP (`encoding/xml`, no dependency); the session is
  refreshed once on an `INVALID_SESSION_ID` fault.

Flags may go before or after the SOQL. The client follows `nextRecordsUrl`
pagination and refreshes the access token once on a 401. End-to-end this runs
in ~0.3 s vs ~4.5 s for `sf data query`.

## Deploying metadata (`sff deploy`)

The reverse of `sff retrieve`: recomposes source-format metadata into a
metadata-format package and deploys it via the Metadata API (SOAP `deploy` +
`checkDeployStatus`). Select what to deploy with `-d` (a whole source
directory), `-m Type:Name` specifiers, or `-x package.xml`. Decomposed types are
folded back into one file, static resources are re-archived, and the
`package.xml` manifest is built from the files found.

```sh
sff deploy -d force-app/main/default                       # a whole source dir
sff deploy -m ApexClass:MyClass -m LWC:myCmp               # specific components
sff deploy -m ApexClass                                    # bare type = all members (*)
sff deploy -x manifest/package.xml --check-only            # from a manifest, validate only
sff deploy -d force-app -l RunSpecifiedTests --tests MyTest # run specific Apex tests
sff deploy -d ./mdapi --metadata-format                    # deploy a metadata-format dir as-is
sff deploy -m ApexClass:MyClass -t                         # fast Tooling-API deploy (--tooling)
sff deploy -m ApexClass:MyClass --dry-run                  # build & print the manifest, don't deploy
sff deploy --changed                                       # deploy what changed in git (vs HEAD)
sff deploy --commit HEAD~1 -c                              # validate one commit's changes
sff deploy --changed --destructive                         # also delete removed components from the org
```

Notes:
- **Selection**: `-d` recomposes everything under a directory; `-m`/`-x` resolve
  the named members against the sfdx project (found by searching up from the
  current directory, override with `--project-dir`). A bare `-m ApexClass`
  selects all of that type (`*`). Members with no local files are warned about,
  not fatal.
- **Recomposition** is the inverse of retrieve's conversion: `CustomObject`/
  `CustomObjectTranslation`/`Bot` children are folded back into the composed
  file, and `StaticResource` directories are re-zipped (single-file resources
  become the `.resource` binary). Classification is driven by the org's
  `describeMetadata` catalog, with built-in fallbacks when it's unavailable.
- LWC/Aura bundles deploy verbatim; sf's default-ignored files (`__tests__/`,
  `*.test.js`, `jsconfig.json`, `.eslintrc.json`) are excluded.
- **`--metadata-format`** skips recomposition and deploys the `-d` directory
  as-is — it must already be in metadata format with a `package.xml` at its root
  (the reverse of `sff retrieve --metadata-format`). The existing manifest is
  used verbatim rather than rebuilt.
- **`--tooling`** is a fast path for the daily edit loop, deploying via the
  Tooling API instead of a Metadata API round-trip. Apex/Visualforce
  (`ApexClass`/`ApexTrigger`/`ApexPage`/`ApexComponent`) go through a
  `MetadataContainer`; Aura bundles upsert their `AuraDefinition`s by DefType and
  LWC bundles upsert their `LightningComponentResource`s by file path — all
  **must already exist in the org** (referenced by id). `StaticResource`s are
  upserted directly (created if absent). `-d` deploys the supported components
  under a dir and skips the rest, while `-m`/`-x` reject unsupported types and
  wildcards. `--check-only` works for Apex/VF but is rejected when static
  resources, Aura, or LWC are in the selection (the Tooling API has no
  validate-only mode for them). `--metadata-format`, `--ignore-errors`,
  `--ignore-warnings`, and `--test-level`/`--tests` do not apply and are
  rejected.
- **`--changed` / `--commit <sha>`** deploy straight from git: the working tree
  vs `HEAD` (staged, unstaged, untracked) or one commit's own changes. Changed
  files map to narrow components (e.g. one field, not the whole object).
  Components whose files were all deleted/renamed are only reported unless you add
  `--destructive`, which removes them from the org in the same deploy.
- `--check-only` validates without saving; `--test-level` (`NoTestRun`,
  `RunSpecifiedTests` with `--tests`, `RunLocalTests`, `RunAllTestsInOrg`)
  controls Apex tests; `--dry-run` builds the package and prints the manifest
  without contacting the org's deploy endpoint.
- Component and test failures are printed per line; the process exits non-zero
  when the deploy doesn't succeed.

### Deploy history (`sff deploy list` / `sff deploy report`)

The same data as Setup → Deployment Status (`DeployRequest` via the Tooling API,
about 180 days of history).

- `sff deploy list` — recent deploys and validations, newest first: Id, status,
  kind, start time, duration, author, components and tests. Filters: `-n/--limit`,
  `--status`, `--since`, `--until`, `--mine`, `--check-only`; `--json` for scripts.
- `sff deploy report <id>` — what the deploy did to each component (`Created`,
  `Changed`, `Deleted`, `Unchanged`) plus component errors. `--tests` adds Apex
  test results and per-class code coverage.
- `sff deploy report` with no Id in a terminal opens an interactive picker
  (↑/↓, `/` to filter, Enter to select, `q` to quit) over the same filters as
  `list`, then prints the report.

## Comparing with the org (`sff diff`)

Fetches a component's source from the org and compares it with the local copy.
Apex flat files (`.cls`/`.trigger`/`.page`/`.component`) and LWC/Aura bundles
use the fast **Tooling API** path; the target may be a path or a bare name
(searched from the current directory). **Any other metadata** is retrieved via
the **Metadata API** and converted back to source format, so you can diff
objects, fields, layouts, flows, permission sets, static resources, and more.

```sh
sff diff MyClass                      # unified diff to stdout, exit 1 if differs
sff diff force-app/.../lwc/myCmp      # bundle (directory diff)
sff diff MyClass OtherClass lwc/myCmp # several targets at once
sff diff classes/                     # a directory: recurses into all metadata
sff diff force-app/main/default/objects/Account/fields/Foo__c.field-meta.xml
sff diff force-app/main/default/objects/Account   # the whole object subtree
sff diff force-app/main/default/objects            # every object, one retrieve
sff diff force-app/main/default                     # the whole project
sff diff MyClass --retrieve           # force the Metadata API path
sff diff MyClass -o pr-dev
sff diff --changed                    # every component changed in git vs HEAD
sff diff --commit HEAD~1              # components one commit touched
```

Each argument may be a file, an lwc/aura bundle, or a **directory**. A directory
on the Metadata API path is walked and every component beneath it is collected
into a **single retrieve** — a single component (`objects/Account`), a whole type
folder (`objects/`, `layouts/`), or any broader directory (`force-app/main/default`)
all work. Multiple targets are diffed in sequence; a missing/failed target is
reported but doesn't abort the rest, and the exit code is 1 if any target differs
or fails.

For **decomposed** metadata the diff mirrors IC2: pointing at a child file (a
field, validation rule, list view, …) retrieves its parent type whole
(`CustomObject`), converts it to the same decomposed source layout, and shows
just that file's diff; pointing at the component directory diffs the whole
subtree. The metadata type for non-decomposed paths is resolved from the org's
describe catalog, so the Metadata API path needs an sfdx project. Use
`--retrieve` to force the Metadata API path even for Apex/LWC/Aura.

Viewer selection (for a GUI/terminal diff tool instead of stdout):

```sh
export SFF_DIFF='idea diff {remote} {local}'   # e.g. in ~/.zshrc
sff diff MyClass                               # opens the configured viewer
sff diff MyClass --exec 'code --diff {remote} {local}'   # one-off override
```

- `--ignore` controls whitespace handling in the **built-in** diff (an external
  viewer uses its own setting): `none` (default), `trim` (leading/trailing
  whitespace), `whitespace` (all whitespace), `whitespace-blank` (whitespace and
  blank lines). Lines are matched on the normalized form but displayed verbatim.
- Resolution order: `--exec` → `$SFF_DIFF` → built-in unified diff.
- `{remote}` is a temp file (flat) or directory (bundle); `{local}` is the
  working copy. Org content is normalized (CRLF→LF, trailing whitespace, final
  newline matched to local) so only real differences show.
- The built-in fallback computes the unified diff in-process (via go-difflib),
  so it needs no external `diff` binary and behaves identically on Windows,
  macOS, and Linux. Bundles are diffed file-by-file (a file present on only one
  side diffs against an empty counterpart). This replaces the old `sf-compare`
  script.
- Output is colorized like git (added green, removed red, hunks cyan) when
  stdout is a terminal; it stays plain when piped/redirected or when `NO_COLOR`
  is set. On Windows, ANSI processing is enabled on the console automatically
  (no-op on Windows Terminal, which already supports it). When a target matches
  the org, sff prints `✓ <name>: no differences` (to stderr) and exits 0 — exit
  1 means at least one target differs.

## Deleting metadata (`sff delete`)

Deletes components from the org with a destructive Metadata API deploy, then
removes their source files from the local project (only after the org-side
delete succeeds). Select with `-d` (files/dirs) or `-m Type:Name`.

```sh
sff delete -d force-app/main/default/classes/MyClass.cls
sff delete -m ApexClass:MyClass -m LWC:myCmp
sff delete -m CustomField:Account.Legacy__c -r        # -r: no confirmation prompt
sff delete -m 'ApexClass:EUR_Score*' --dry-run        # patterns; list + manifest only
sff delete -m ApexClass:NotInProject --org-only       # org only, ignore local files
sff delete -d force-app/main/default/objects/Account/fields --check-only
```

A single file maps to its narrowest component (a field file deletes just that
field); bundles, static resources and classes take all their files. Without
`-r` you confirm the list first. `--check-only` validates without touching the
org or disk.

## Refreshing the project (`sff pull`)

Re-syncs the whole local project with an org: it snapshots which types/members
(and folders) your files already track, wipes the package directories, retrieves
that same scope and writes it back in source format at the same paths — custom
folder layouts included. Review with `git status`/`git diff`.

```sh
sff pull -o pr-dev
sff pull --ignore whitespace-blank     # drop whitespace-only changes from the result
```

It refuses to run on a dirty git tree unless `--force` is given.

## Apex tests (`sff test`)

Runs Apex tests via the Tooling API and prints per-method results; exits 1 if any
test fails.

```sh
sff test -n MyTest                                  # a class
sff test -n MyTest.testInsert -n OtherTest -c       # methods/classes + code coverage
sff test -l RunLocalTests --code-coverage           # all local tests
sff test -n MyTest -c --detailed-coverage           # + per-test-method coverage per class
sff test -n MyTest --concise                        # failures + summary only
sff test -n MyTest --json
sff test report 707G500001dI7V4 -c                  # re-show a past run by Test Run Id (like sf apex get test)
sff test -l RunLocalTests --async                   # queue, print the Test Run Id, exit
sff test -l RunLocalTests --async -w 30 -c          # wait up to 30 min here; on timeout the Id is printed
sff test list --mine --since 1d                     # recent test runs
sff test report                                     # pick a recent run interactively
sff test -n 'Account*Test' --dry-run                # * wildcards in class names; --dry-run lists the matches
```

Results stream per class while the run progresses; the final report uses the same
tables as `sf apex run test` (Test Results, Test Summary). `-c/--code-coverage` adds
"Apex Code Coverage by Class" (percent + uncovered lines, sorted by name) and the
org-wide percentage; `--detailed-coverage` replaces Test Results with the per-test
coverage table; `--concise` keeps only failing tests and the summary.

`sff test report <test-run-id>` (or `-i`) prints the same report for an earlier run, with
the same `-c`, `--detailed-coverage`, `--concise` and `--json` flags. Coverage comes from the
org's current coverage data, which later runs overwrite, so it may differ from that run's.
Without an Id in a terminal it shows a picker of recent runs (`sff test list` filters:
`-n`, `--status`, `--since`, `--until`, `--mine`). `--async` only queues the run and prints its Id;
add `-w N` to wait up to N minutes instead.

## Manifests from git (`sff manifest`)

Builds `package.xml` and `destructiveChanges.xml` from git changes — offline, no
org needed. Same selection as `sff deploy --changed/--commit`.

```sh
sff manifest --changed                  # print to stdout
sff manifest --commit HEAD --out manifest    # write both files into ./manifest
sff manifest --changed --json
```

## Roadmap

- [x] `pkg/auth` — read `sf` auth files, Keychain decrypt, token refresh
- [x] `pkg/sfapi` — REST client with auto-refresh on 401
- [x] `sff query "SELECT ..."` — SOQL with pagination, table / `--json` / `--csv` output (~0.3s), parallel composite pagination, streamed JSON/CSV
- [x] `sff retrieve` — Metadata API (SOAP), `-m`/`-x`, source-format by default (`--metadata-format` for raw)
- [x] `sff org list metadata-types` — describeMetadata catalog (cached in `~/.sff`)
- [x] source-format decomposition for `CustomObject`/`CustomObjectTranslation`/`Bot` (byte-identical to sf)
- [x] source-format conversion for `StaticResource` (content-type rename + archive expansion)
- [x] `sff diff` — compare local Apex/LWC/Aura against the org (Tooling API)
- [x] `sff deploy` — Metadata API deploy from source format: `-d` dir / `-m`/`-x` members (recompose + `package.xml`), `--check-only`/`--test-level`/`--dry-run`/`--metadata-format`/`--ignore-errors`/`--wait`; `--tooling` fast deploy via the Tooling API (Apex/VF + Aura/LWC + static resources)
- [x] `--tooling` via **Tooling Composite** (`/services/data/vXX/tooling/composite`):
  collapses the per-component sequential round-trips into one call. The Apex
  container flow chains `MetadataContainer` → `<Type>Member` (`@{container.id}`)
  → `ContainerAsyncRequest` in a single composite (≤25 subrequests, so ≤23
  members per call → chunk container/members/request when larger); Static/Aura/
  LWC upserts batch the same way (`allOrNone:false` to keep per-file errors).
  It's the *Tooling* composite, not the standard REST `/composite` (whose
  subrequests are limited to a fixed resource set). Polling stays unchanged.
- [x] `sff pull` — refresh the whole project from an org
- [x] `sff delete` — destructive deploy + local source removal (`--org-only`, patterns)
- [x] `sff test` — Apex tests via the Tooling API, with code coverage
- [x] `sff manifest` and `deploy`/`diff` `--changed`/`--commit` — git-driven selection
- [x] `sff update` — self-update from GitHub releases
- [ ] `sff apex run`, `sff data get/create/update/delete`

## Use as a library (`pkg/`)

The CLI is a thin cobra wrapper (`internal/cli`) over reusable packages under
`pkg/`. They're importable on their own, so you can build a different CLI, an
HTTP service, or a one-off script on top of the same credential handling and
API clients:

```sh
go get github.com/illiakochedykov/sff/pkg/sfapi
```

| Package | What it gives you |
|---|---|
| `pkg/auth` | Resolve `sf`'s stored credentials (`auth.Resolve(alias)`, `""` = default org), Keychain decrypt, token refresh. |
| `pkg/sfapi` | REST + Tooling client with auto-refresh on 401: `Query`, `QueryTooling`, `QueryStream` (ordered page-by-page callback, parallel composite pagination), `Describe`/`DescribeGlobal` (REST or Tooling), `ToolingDeploy`, plus `Columns`/`FlattenRecords`/`Field` record helpers. |
| `pkg/mdapi` | Metadata API SOAP client: `Deploy`/`DeployAndWait`, `Retrieve`/`RetrieveAndWait`, `DescribeMetadata`, and zip/manifest helpers. |
| `pkg/source` | Source-format ↔ metadata-format conversion (decompose/recompose, static resources). |
| `pkg/project` | Locate and read the surrounding sfdx project. |
| `pkg/progress` | Optional spinner + elapsed-timer UI (`progress.Start`/`StartOn`) to render the API clients' progress callbacks; an inert no-op off a TTY. |

A minimal query, reusing the same credentials as the CLI:

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/illiakochedykov/sff/pkg/auth"
	"github.com/illiakochedykov/sff/pkg/sfapi"
)

func main() {
	// "" = the configured default org; pass an alias or username otherwise.
	org, err := auth.Resolve("")
	if err != nil {
		log.Fatal(err)
	}

	client := sfapi.New(org) // auto-refreshes the access token on a 401
	records, total, err := client.Query(context.Background(),
		"SELECT Id, Name FROM Account LIMIT 5")
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("%d total\n", total)
	for _, r := range records {
		fmt.Println(sfapi.Field(r, "Name"))
	}
}
```

The Metadata API client is silent by default; opt into verbose SOAP tracing by
setting a `Logger` (the CLI does this from `SFF_DEBUG`):

```go
md := mdapi.New(org)
md.Logger = mdapi.NewWriterLogger(os.Stderr, "[mdapi] ") // nil = no tracing
res, err := md.DeployAndWait(ctx, zipBytes, mdapi.DeployOptions{}, nil)
```

`internal/cli` stays internal — it's the wrapper, not the API. Everything meant
for reuse lives under `pkg/`.

## Build

```sh
go build -o sff .
./sff --version
./sff --help     # command tree (built on cobra)
```
