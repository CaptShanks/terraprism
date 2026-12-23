# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.15.0] - 2026-12-23

### Changed

- State explorer (`terraprism state list|show|rm`) rebuilt on the plan
  view's foldable tree. The whole state now comes from one
  `terraform show -json` call, read inside the TUI so the screen opens
  immediately. It replaces a blocking `state list` up front plus one
  `state show` subprocess per resource opened, and `state rm`/`taint`/
  `untaint` and the reload after them no longer freeze the UI.
- State explorer keys: `D`/`T`/`U` (were `d`/`x`, `t`, `u`) for
  rm/taint/untaint, since `d`/`u` now page like the plan view. `Enter`
  expands a resource in place instead of opening a separate detail view.
- State explorer search matches every word of the query as typed instead
  of fuzzy letters. Fuzzy matching over ARNs and ids accepted most of a
  real state (`kms` matched 300 of 434 resources containing no "kms").
  Each word is highlighted, and a row matched by its id/arn/name rather
  than its address shows that value.
- State explorer footer spells out what each key does (`D: remove from
  state`, `T: taint (replace on next apply)`) instead of abbreviations,
  dropping less-used keys on narrow terminals rather than shortening
  them; "marked" is now "selected".
- State explorer looks like the plan/apply view: rows use the plan's
  action palette and symbols (data sources `≤` in the read color, tainted
  `±` "will be replaced on next apply", deposed `-` "will be destroyed on
  next apply"), status messages are the plan/apply full-width banners,
  and loading shows the same running-command banner with the output pane
  open, hiding it once the state is shown.
- State explorer groups resources by type (`aws_iam_role (30)`,
  `data.aws_partition (34)`), managed types first, each group a foldable
  header in its own color with its resources in that color, so groups
  read as blocks. Neighboring groups always differ; tainted and deposed
  resources keep their warning colors. Space on a group header selects
  or unselects the whole group. Search matches the resources inside
  groups, opens the groups holding a match, and puts the cursor on the
  first match.

### Added

- Plan view: `Tab` switches the keys between the output pane and the plan
  while both are on screen, so the plan can be browsed, folded and
  searched while `plan`/`apply` output streams. The plan gets most of the
  screen while it has focus; quitting stays disabled until the command
  finishes.
- State explorer: resource values shown as a foldable tree (JSON policies
  pretty-printed, multi-line strings and user_data readable), secrets
  redacted until `x`, tainted/deposed badges and each resource's id on
  its row, a header summary (resources, data sources, modules, tainted,
  selected), search by identifying values (`id`, `arn`, `name`, ...), sort
  by module, `Y` to copy a resource as JSON, `r` to reload, address
  arguments as filters (`terraprism state show module.vpc`), and an
  output pane logging every state command and its output.
- State explorer `M`: move or rename in state (`state mv`). One resource
  gets a new address (prompt prefilled with the current one); a
  selection moves into a module, each resource keeping its own address
  within it. Destinations already in state are rejected before anything
  runs; confirmation required, infrastructure untouched.
- State explorer `f` filters to managed resources, data sources,
  tainted or deposed; `[`/`]` jump between resource type groups.
- State explorer `?` key reference: every key grouped by task with a
  plain-words description, including what `D`/`M`/`T`/`U` do to real
  infrastructure, and a legend for the row colors and symbols. Scrolls
  with `j`/`k` on short terminals.

### Performance

- Plan and state views render only the rows on screen instead of the
  whole tree on every keystroke: a cursor move on a 10,000-resource state
  went from ~17ms to ~0.2ms, and on a real 434-resource state from ~1ms
  to ~0.3ms. Search keystrokes no longer rebuild a parent map of every
  node or re-lower-case every row's search text (10,000 resources:
  ~11ms to ~1ms per key).

### Fixed

- `terraprism --version` and the self-update check now report the
  release's real version. `version` was a constant, which Go's
  `-ldflags -X` silently ignores, so release builds and `make build`
  always reported the hardcoded `0.14.0`. A leading `v` from the tag is
  stripped. (#20)
- Plan and state views: an applied search, an active filter, a sort
  status line or a plan/apply banner each added lines the layout didn't
  budget for, so the screen grew past the terminal and pushed the title
  off the top.
- State explorer: building the tree for a real 434-resource state took
  ~250ms on every load, reload and sort (now ~50ms), because word-wrapping
  long single-token values (base64, certificates) was quadratic in their
  length. Values over 4KB are shown as a 1,000-character preview.
- Plan and state views rendered 2 lines taller than the terminal, which
  pushed the title off the top of the screen.
- The plan view's first frame could show every resource expanded until
  the first keypress; default fold state is now applied before the tree
  is drawn, which also makes building the tree for a large plan or state
  linear instead of quadratic (2,000-resource state: 1.2s to 47ms).
- `taint`/`untaint` from the state view now pass the user's `-state=`
  flag, like `state rm` already did.
- State explorer: `-id=<id>` was ignored after the move to `show -json`;
  it again shows only the resource with that id, as `state list -id`
  does.
- State explorer: empty maps and lists showed as `null`; they now show as
  `{}` and `[]`.
- State explorer: a newline or terminal escape in a resource id or
  matched value split its row or reached the terminal; it is now shown
  escaped (`\n`, `\x1b`).
- Plan and state views: a deposed object (left behind by a failed
  `create_before_destroy` replacement) shared its row ID with the current
  object at the same address, so expanding, the cursor and `Y` could act
  on the wrong one. Each now gets its own row, and the state header
  counts deposed objects separately.
- State explorer: remove/taint/untaint/move confirmations were cut off at
  one line, hiding long addresses, the move destination and the y/cancel
  choice; they now wrap.
- State explorer: header counts are no longer inflated by data sources
  ("3 resources, 1 data source" rather than "4 resources, 1 data
  sources"), and use the singular for one.
- State explorer: a search hit on a value after a long module address
  was cut off at the screen edge; the snippet now fits the row and always
  shows the whole match.
- Search bar said "(1/0 matches)" once the only match was gone; it now
  says "no matches".
- Plan view: while `plan` runs, or after it fails, the empty tree blamed
  filters ("No resources match the current filters"); it now says the
  plan is running or failed. `tab: browse plan` is now listed first in
  the output-pane footer, so a narrow terminal doesn't cut it off, and
  it's only offered once there is a plan to browse.

## [0.14.0] - 2026-12-02

### Added

- Live streaming: `terraprism plan`/`apply`/`destroy` now open the TUI
  immediately, before `plan` even runs, with a hideable output pane
  (`o`) that streams `terraform`/`tofu`'s real output live — for both
  the `plan` phase and, once confirmed, `apply`.
- Output pane search — `/` highlights every matched occurrence in the
  visible text, not just scrolls to it.
- Output pane word wrap — toggle with `w` (off by default); wrapped
  lines never need horizontal scrolling even when they contain long
  unbreakable tokens (ARNs, hashes, etc.).
- Output pane horizontal scrolling — `h`/`l` or `←`/`→` to inspect long
  lines when word wrap is off.

### Changed

- `internal/tfplan` rewritten to decode `terraform show -json` via
  `hashicorp/terraform-json` into a pre-diffed attribute tree, replacing
  the previous regex/text-based plan parser.
- The interactive tree/search/filter/sort layer moved into
  `internal/foldtree`, a generic, plan-agnostic TUI toolkit (also used by
  the new output pane and by `cmd/foldtree-demo`), with `internal/tui`
  reduced to a thin Terraform-specific adapter on top of it.

### Fixed

- Attributes — and whole nested blocks, e.g. a `helm_release`'s
  `metadata` — that exist before an apply and become wholly unknown on
  update now correctly show "(known after apply)" instead of rendering
  as a plain deletion. A collapsed block whose entire value is unknown
  now shows the same marker on its own collapsed summary line, not just
  once expanded.
- `c` now collapses the nearest collapsible ancestor when pressed on a
  leaf row (previously a no-op there, since only resources and nested
  blocks are themselves collapsible — most attribute rows are leaves).
- History bookkeeping no longer re-reads and re-parses every history
  file's full plan payload on every single plan/apply run just to check
  file ages for cleanup; it now reads only the small metadata block each
  file starts with.
- The cached "update available" result is invalidated when the running
  version changes, instead of replaying a stale answer for up to the
  full 7-day cache interval.
- Restored fold/collapse for multi-line string diffs, fixed viewport
  oscillation/drift at free-scroll boundaries, and fixed mouse-wheel
  scroll snapping at the top/bottom of the list.
- CI: `golangci-lint` was failing outright — `.golangci.yml` uses the v2
  config schema, but CI was pinned to a v1 binary that doesn't recognize
  it. Bumped `golangci-lint-action`/`golangci-lint` to the v2 line, and
  fixed the two `staticcheck` findings that surfaced once linting could
  actually run.
- CI: fixed 8 `gosec` findings — unchecked errors on best-effort cleanup
  calls (`pw.Close()`, temp plan-file removal) in `internal/runner`.
- CI: bumped `actions/checkout`, `actions/setup-go`, `golangci-lint-action`,
  and `gosec` off versions that targeted the now-deprecated Node.js 20
  runner.

### Performance

- Replaced per-call lipgloss styling with precomputed ANSI wrapping on
  the hottest per-row render path, avoiding a user-visible stall on
  large plans.

## [0.12.0] - 2026-05-01

### Added

- Generic collapsible sub-blocks in expanded plan resources for large maps, lists, and heredocs.
- Sub-object navigation in expanded resources: `j`/`k` can move into foldable blocks, and `Enter`/`Space`, `h`, and `l` toggle the selected block.
- Scoped recursive fold controls: `e` and `c` expand or collapse all foldable content under the selected resource or sub-block.
- Global fold controls: `E` and `C` expand or collapse all visible resources and nested foldable blocks.
- Paired remove/add heredocs render as a single foldable diff section instead of separate old/new heredoc blocks.
- Adjustable diff context controls: `+`/`=` show more unchanged context around diff hunks, and `-` shows less.
- One-line viewport scrolling with `Ctrl+E` and `Ctrl+Y` for reviewing large expanded blocks without changing selection.

### Fixed

- Preserve YAML indentation inside heredoc attributes such as `kubectl_manifest.yaml_body_parsed`, including nested Kubernetes lists.
- Avoid hardcoded provider-specific hiding for noisy `helm_release.metadata` output by using generic collapsible blocks instead.

## [0.11.0] - 2026-02-25

### Added

- `terraprism upgrade` — upgrade to the latest release with a single command
- Version check — `terraprism version` shows an update hint when a newer version is available
- TUI footer nudge — when a newer version exists, a timely check (7-day cache) displays an update prompt at the bottom of the screen
- Curl fallback — if self-update fails (e.g. read-only install location), the command prints the manual upgrade instruction
- `TERRAPRISM_SKIP_UPDATE_CHECK` — set to 1, true, or yes to skip all update checks
- `TERRAPRISM_UPDATE_CHECK_INTERVAL` — days between TUI update checks (default: 7)

**Upgrade from v0.10.0:** Run `terraprism upgrade` or re-run the install script.

## [0.10.0] - 2026-02-24

### Added

- Terraform/OpenTofu command passthrough — run any terraform/tofu command through terraprism
- `terraprism init`, `terraprism validate`, `terraprism fmt`, `terraprism output`
- `terraprism state list`, `terraprism import`, `terraprism workspace`, `terraprism graph`
- `terraprism console`, `terraprism show`, `terraprism providers`, and more

### Removed

- `--tofu`, `--light`, `--dark` flags — use `TERRAPRISM_TOFU` and `TERRAPRISM_THEME` env vars instead

**Note:** If you relied on these flags, set the corresponding env vars or update your scripts.

### Changed

- Cleaner dispatch: `terraprism init -h` shows terraform help, not terraprism help

## [0.9.0] - 2026-02-24

### Added

- `TERRAPRISM_TOFU` — set to 1, true, or yes to use OpenTofu instead of Terraform
- `TERRAPRISM_THEME` — set to "light" or "dark" to force color scheme
- CLI flags override env vars when both are specified

## [0.8.0] - 2026-02-24

### Added

- Status filter — filter resources by action (create, destroy, update, etc.)
- Sort — sort resource list by default, action, address, or type
- Sort picker includes hints for each option
- Esc key clears filters from main view or filter picker

## [0.7.0] - 2026-02-23

### Added

- Diff engine with LCS and git-style context diffs
- Word wrap for plan output
- Base64 userdata decoding — decodes `user_data_base64` blocks in diffs for readability
- Granular diff highlighting (additions, deletions, context)
- History picker with scrolling and alt screen
- VHS demo script and README updates with demo GIF

## [0.6.0] - 2026-01-14

### Added

- Full working directory path in history list and picker
- Color-coded output: plan (blue), apply (green), destroy (red)
- Color-coded status: SUCCESS (green), FAILED (red), CANCELLED (yellow)
- Auto-cleanup: removes old files when count exceeds 100
- fzf-style search now includes path in history picker

### Fixed

- Separator width alignment (86 chars)
- Header PATH column padding
- Path column padding for consistent line width
- Unknown option error handling in history list
- Underscore sanitization in project names
- Parser edge case handling for projects named 'plan/apply/destroy'

## [0.5.0] - 2026-01-14

### Added

- `terraprism history list` — list all history with index numbers
- `terraprism history view` — interactive picker with j/k navigation
- `terraprism history view <#>` — view by index (1 = most recent)
- fzf-style multi-term search in picker (`/` to search)
- Project name included in history filenames

### Fixed

- Fix separator width alignment (70 chars)
- Sanitize underscores in project names (filename delimiter)
- Handle edge cases in filename parser (projects named 'plan' etc.)
- Error on unknown options in history list
- Fix header column alignment with printf formatting

## [0.4.0] - 2026-01-14

### Added

- `terraprism version` command to show terraform/tofu version

## [0.3.0] - 2026-01-10

### Fixed

- Remove ineffectual assignment (linter fix)

## [0.2.1] - 2026-01-08

### Fixed

- Fix gofmt formatting issues
- Remove emojis from README

## [0.2.0] - 2026-01-08

### Added

- Streamlined apply workflow — `terraprism plan` and `terraprism apply` go straight to TUI after running `terraform plan` (no intermediate prompt)

### Changed

- Remove intermediate prompt in apply mode

### Fixed

- Fix duplicate model declaration build error

## [0.1.0] - 2026-01-07

### Added

- TUI for Terraform plan review and apply — interactive terminal UI to review plan output and run apply
- Curl installer for quick setup
- CI/CD workflows for releases

### Fixed

- Remove unused code and fix deprecations
- Remove `borderColor`, fix deprecated viewport methods
- CI: use Go 1.22 and add golangci config

[Unreleased]: https://github.com/CaptShanks/terraprism/compare/v0.15.0...HEAD
[0.15.0]: https://github.com/CaptShanks/terraprism/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/CaptShanks/terraprism/compare/v0.13.0...v0.14.0
[0.12.0]: https://github.com/CaptShanks/terraprism/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/CaptShanks/terraprism/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/CaptShanks/terraprism/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/CaptShanks/terraprism/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/CaptShanks/terraprism/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/CaptShanks/terraprism/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/CaptShanks/terraprism/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/CaptShanks/terraprism/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/CaptShanks/terraprism/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/CaptShanks/terraprism/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/CaptShanks/terraprism/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/CaptShanks/terraprism/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/CaptShanks/terraprism/releases/tag/v0.1.0
