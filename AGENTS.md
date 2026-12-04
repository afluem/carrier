# AGENTS.md

Instructions for coding agents working on this repository.

## Commands

- `just check`: gofmt, go vet, staticcheck, race tests, govulncheck, in
  every module of `modules`. Run it before and after a change, with
  `CARRIER_TEST_DATABASE_URL` set so `sqlqueue`'s tests run; a change
  is done when it passes.
- `just check-ci`: what CI runs (adds `go mod tidy -diff`).
- `just docs`: serve the documentation site; `just docs-build` builds it.
- `just bench`: the benchmarks.

## Layout

- `carrier.go`: package doc, `Message`, `Reply`, `Error` and its sentinel
  errors, `Refuse` (a failure the sender decides, classified as a reply).
- `session.go`: `Dialer`, `TLSMode`, `Session` (`Dial`, `Send`, `Reset`,
  `Close`), `Result`, `Refusal`, `Verify`, and `replyLimit`, under the
  text layer only (`setText`, again after STARTTLS), which `cmd` and
  `read` reset to `MaxReply` before each reply.
- `mx.go`: `Resolver`, `MailHosts`.
- `destination.go`: `PublicOnly`, the default of `Engine.Destination`,
  and `ErrDestination`; `deliver` checks each address before
  `attempt`, so a refused one opens no session and feeds no controller.
- `engine.go`: `Engine` (`Run`, a rolling claim that counts the items in
  flight with a semaphore; `Once`; `Deliver`, whose `deliver` stops at
  `MaxAddresses` tried and `MaxSessions` opened, counted by `attempt`
  for new sessions only; `Close`; `handle` delivers
  and calls `record`, which retries `Queue.Record`, then
  `OnRecordError`), `Queue`,
  `Item`, `Source`, `Outcome`, `Status`, `SessionLog`, `Line`, `reasonOf`,
  `Clock`, `DeferUntil`, and the Engine's defaults.
- `path.go`: the shaping state of a path at run time. The
  overrides live on the Engine (`Engine.overrides`), each holding the
  paths it names (`Override.holds`); `refresh` combines a pool's
  controllers and the overrides that hold it into `limits` and reports the
  difference from the last `limits` seen as a `Transition`, so every
  change (a signal, a ramp step, a pause or override that ended) is
  emitted once; `observe` feeds a result to the controllers and wakes
  the pool. `admit` takes the item's rate token (and returns what it spent, which `refund` gives back when `Engine.Admit` defers) after the MX
  lookup, which names the provider, and before any address lookup or
  session; a pause or a rate with no room fails as `pauseError` or
  `rateError`, which `reasonOf` reads. `Paths` (with `status`) and
  `OnTransition` (through `emit`) expose the state.
- `pool.go`: the session pool. One `pool` per (`Source.Addr`, provider)
  holds the path's `controller` and `rateCtl` and embeds `sessions`
  (the open count, the idle sessions keyed again by host and address,
  and the `wake` channel), whose methods (`take`, `put`, `drop`,
  `expire`, `drain`, `signal`) run under `Engine.mu` and return the
  sessions to close; `closer` ends them with QUIT in the background and
  `Close` waits for it, one `CommandTimeout` for all. `acquire` waits on
  `wake`, which `release`, `observe` and `change` close, until
  `route.startBy` (`AttemptTimeout`, on the Engine clock); after
  `Close`, `Engine.closed` makes `release` close every session until
  `Run`. `sweep` closes idle sessions past `IdleTimeout` (as `acquire`
  does on use), so `Paths` and `Snapshot` never wait on a server, then
  forgets a path unused for `PathTTL` with no session, pause or
  override (`pool.used`, set by `Engine.pool`), emitting `path-pruned`;
  `Run`, `Paths` and `Snapshot` call it. `pool_internal_test.go` tests
  `sessions` and `closer` without an Engine.
- `shaping.go`: `Classify` and the ordered `shapingRules` (enhanced
  codes, then tokens), `Signal`, `Class`, `Scope`, `State`,
  `Transition`, `PathStatus`, and `controller`, the adaptive limit of one
  path (slow start, one fewer on a connection signal or a deferral
  window, pause then one connection on a throttle signal).
- `providers.go`: `Provider`, `DefaultProviders`, `ProviderOf` (every MX
  host must match a suffix), `Site` (the name of an unmatched MX set).
  `Engine.provider` picks the path's provider after `MailHosts`;
  `ceiling`, `rateCeiling` and `messagesPerSession` read the Engine's
  functions, then the provider (`known`, by name in `providers`), then
  the defaults.
- `limits.go`: `rateCtl` (cut and ramp; `observe` cuts once per signal
  pause, skipping a throttle that arrives while `ctl.until` is ahead), `take` (GCRA), `Override`,
  `Engine.Override`, `PreviewOverride` (under `omu`, like a write; the same checks, then `status`
  of a copy of each pool under the overrides with `o` swapped in; it
  never calls `refresh`, `emit` or `newID`), `SetOverrides` (reconciles keyed overrides to the
  caller's list, all or none, cancelling as its actor),
  `CancelOverride` (with the canceller's actor and reason), `Overrides`, `set`
  (adds an override or changes the one with its `Key`), `change` (applies
  an override and emits a transition on each path it holds), and
  `limits`, what a path may do at one moment, with what binds each limit
  (`bounds`, `Bound`) for `PathStatus`. Writes to overrides hold
  `Engine.omu`, so a `Key` is looked up and applied in one step.
- `tlspolicy.go`: `TLSPolicy` (`Matches`, RFC 8461 patterns),
  `PolicyType`, `TLSResult` and `tlsResult`, the RFC 8460 result of one
  connection. Fetching and caching a policy belong to the caller
  (`Engine.TLSPolicy`); `deliver` filters the hosts of an enforced policy,
  `session` dials it with `TLSRequired` and sets the result, and
  `acquire` reuses only a verified session for it.
- `snapshot.go`: `Snapshot` (version, time, paths and overrides),
  `PathState`, `RestoreNote`, `MaxSignalPause`, `Engine.Snapshot` and
  `SnapshotSource` (one source's paths and overrides, for a handover),
  `Restore` (merges into a running Engine: replaces the paths it names,
  adds overrides, keeps one in force with the same ID or `Key`), which sets each path's last seen limits as of
  `Snapshot.At` (`pool.seen`, `pool.held`) so its first `refresh` emits
  what changed while the node was down. A new field of `controller`, `rateCtl` or `pool` that a
  restart must keep goes into `PathState` in the same change, and a field
  that changes meaning bumps `SnapshotVersion`; the deferral window and the
  GCRA arrival time are left out on purpose.
- `queuetest/`: `Run`, the conformance suite of the `Queue` contract,
  and `Harness` (`Expire` optional: its cases, the late delivery and the
  stale claim's deferral by `Item.Claim`, skip without it);
  `memqueue`'s `TestContract` runs it with `Expire`. A change to the
  contract in `Queue`'s doc changes the suite and `memqueue` in the
  same commit.
- `memqueue/`: `Queue`, the in-memory `carrier.Queue` for development,
  tests and examples, and the reference implementation of the contract:
  oldest due first, at most `PerDomain` (`DefaultPerDomain`, twice
  `DefaultConnections`) of one `Item.Domain` in flight, a `Lease`
  (`DefaultLease`, 10 minutes), `Backoff` for a deferral without
  `NotBefore` (one minute doubled up to an hour), `Item.Claim` fencing,
  and `OnRecord`, called outside the lock and in parallel. Not durable;
  it is public API like the root package.
- `spoolqueue/`: `Open`, `Queue`, the durable `carrier.Queue` in a
  directory, standard library only. One file `<id>.msg` per item (a
  JSON `meta` line, then the message), written through a `tmp-` file,
  `fsync`, `rename` and `syncDir`; a deferral rewrites the file, a final
  outcome removes it then syncs the directory. The index (`items`) and
  the claims live in memory, as in `memqueue`; `load` reads the state
  lines at `Open`. Each `entry`'s `io` mutex serializes its records,
  and `writing` keeps `Claim` off an item whose record is on its way to
  disk, so a deferral never brings back a deleted item. `life` (read by
  `Add`, `Claim` and `Record`, written by `Close`) makes `Close` wait for
  them, and `closed` makes later calls return `ErrClosed`, so no file
  changes after the directory lock is released. `lock_flock.go`
  (flock) and `lock_other.go` (an `O_EXCL` file) own the directory. The
  file format in `docs/content/docs/guides/spool-queue.md` is a stored
  contract (`FormatVersion`), as are its measured rates
  (`BenchmarkAddClaimDeliver`), updated when the write path changes.
- `sqlqueue/`: its own Go module (`github.com/afluem/carrier/sqlqueue`),
  so pgx, its test driver, stays out of carrier's `go.mod`. It requires
  a released carrier, never a `replace`: a change that needs new carrier
  API lands in carrier first, and `sqlqueue/go.mod` moves to that
  release in a later commit. Its own release-please package, tagged
  `sqlqueue/vX.Y.Z` with `sqlqueue/CHANGELOG.md`; the root package
  excludes `sqlqueue/`. `Queue` on PostgreSQL 13+ through
  `database/sql`: `Claim` is one statement (`busy` rows in `sending`
  with a live lease per domain, `due` read with `FOR UPDATE SKIP LOCKED`
  up to `ScanFactor` times max, ranked per domain against `PerDomain`)
  that sets `state`, `claims` (the token) and the lease in
  `next_attempt_at`; `Record` locks the row, drops a stale deferral,
  turns a deferral past `GiveUpAfter` into a bounce with
  `carrier.ReasonExpired`, deletes a final item and runs `OnRecord` in
  the same transaction. Without `Queue.Now`, `now()` passes NULL and
  each statement takes the database's `now()`. `Migrate` applies `migrations` under an advisory
  lock; the table in `docs/content/docs/guides/postgres-queue.md` is a
  stored contract: a schema change is a new entry in `migrations`, bumps
  `SchemaVersion` and updates that table. Tests run on
  `CARRIER_TEST_DATABASE_URL`, one schema per test (`open`), skip
  without it and fail without it in CI.
- `carriertest/`: the public test harness, also what the package's own
  tests run on: `MX`, a scripted SMTP server on 127.0.0.1 and in memory
  through `MX.Dial` (for `Dialer.DialContext`), whose `Reply` hook
  answers any command line (or `.` for the end of data) and can `hang`,
  `close`, `reset`, `Drop` and `BreakTLS`, counting connections and the
  peak open at once; `Resolver` from maps; `AnyDestination`; `Clock` (`Add` fires its
  `After` waiters, `Waiting` counts them); `Recorder`, an `OnTransition`;
  `Certificate`, a test CA and server certificate. It is public API: a
  change keeps compatibility like the root package.
- Test helpers: `engine_test.go` has `memQueue` and `engine`; its
  `dead` address 127.0.0.2 has no listener (Linux refuses, macOS times
  out, so tests using it set a short `DialTimeout`). `shaping_test.go`
  has `newClock` and `path`; `session_test.go` has `dialer` and
  `certificate`. `scenario_test.go` runs a throttle, pause and ramp on
  `MX.Dial` and the fake clock, with no socket. `fuzz_test.go` holds the
  fuzz targets (replies, the body on the wire, `MailHosts`,
  `TLSPolicy.Matches`, `Classify`, `Restore`), whose seeds and the
  inputs that once failed (`testdata/fuzz/`) run with `just check`;
  `bench_test.go` and `bench_internal_test.go` the benchmarks. Run one
  target longer with `go test -run '^$' -fuzz '^FuzzWireBody$'
  -fuzztime 30s .`; a failing input it writes to `testdata/fuzz/` is
  kept as a regression case.
- `release-please-config.json`, `.release-please-manifest.json` and
  `CHANGELOG.md` (written by the first release): the release state, for
  two packages, the root (`vX.Y.Z`) and `sqlqueue` (`sqlqueue/vX.Y.Z`).
  `.github/workflows/release.yml` runs release-please on every push to
  `main`; merging its pull request tags the versions, then marks the
  root's release Latest, so a `sqlqueue` release never takes it.
- `docs/`: the documentation site, published to GitHub Pages by
  `.github/workflows/docs.yml`. It is a Hugo module with its own `go.mod`
  that imports `github.com/afluem/hugo-template`. The site holds only
  `hugo.yaml` and `content/`; `params.llms` in `hugo.yaml` feeds
  `llms.txt`. Update the template with
  `go run github.com/gohugoio/hugo@v0.170.1 mod get -u` in `docs/`. A
  behavior change updates the page that describes it, under
  `docs/content/docs/` (`concepts/`, `guides/`, `reference/`,
  `project/`); the README stays an overview with links to the site.
- `research/`: local research notes, git-ignored.

## Rules

- Commit titles are Conventional Commits (`<type>(<scope>): <summary>`,
  lowercase summary, at most 80 characters) and choose the next release
  version through release-please; CI runs `just commit-check` and
  `just title-check`. Never edit `CHANGELOG.md` or
  `.release-please-manifest.json` by hand.
- Dependencies: the standard library and `github.com/afluem/*` modules.
  A package that needs another (a database driver) is its own module,
  as `sqlqueue/`, listed in the justfile's `modules`.
- Every failure a caller sees is an `*Error` with its `Stage`; a reply is
  classified with `bounce.ClassifyReply`; `Temporary` is a 4xx reply or
  no reply at all.
- `Session` means another address or host may take the message now;
  setup failures (connect, greeting, EHLO, STARTTLS) always set it.
  A failure without a reply once the end of data was sent never sets it:
  it wraps `ErrUnconfirmed`, ends the attempt and sets
  `Outcome.Uncertain`, since the server may have the message.
- `Transition.Cause` values are a stored contract, as `Outcome.Reason`:
  add one with its row in `docs/content/docs/concepts/overrides.md` and a test; never rename one. `refresh`
  sets `ramp`, `pause-ended` and `override-expired` (it keeps the
  overrides that held the path, `pool.held`, to tell an expiry);
  `observe` sets `signal`; `change` emits one override cause per path,
  whether or not a limit moved; `sweep` sets `path-pruned`.
- `Outcome.Reason` values are a stored contract: add one with its row in
  the table in `docs/content/docs/concepts/outcomes.md` and a case in `TestEveryOutcomeSaysWhy`
  (a reason only a queue sets, `ReasonExpired`, is tested by that
  queue); never rename one. The step that decides an outcome before a session sets it
  (`deliver`); `reasonOf` derives the rest from `Err`.
- The trace never holds the message body.
- `Send` refuses a `Raw` with a bare CR (`ErrBareCR`, permanent, before
  MAIL) and never rewrites the body, which may be DKIM-signed.
- Every shaping rule carries its source: a receiver's documentation URL,
  `practice` or `proposal`. A rule matches codes and provider tokens, never
  free reply text alone, except the generic "too many connections".
- A `DefaultProviders` entry carries its `Source` and a suffix checked
  with `dig MX` against the provider's domains; the table in
  `docs/content/docs/reference/providers.md` and its date change with it.
- `AttemptTimeout` bounds only the wait for a session (`acquire`); never
  cut a started transaction with a deadline, which would make a sent
  message `Uncertain`. For the same reason `Send` drops ctx's
  cancellation once the server answers `DATA` (`context.WithoutCancel`);
  only `DataTimeout` bounds the message and its reply.
- `Item.Force` skips only the pause and rate the Engine set after a
  signal (`limits.forced`, `admit`, `acquire`), never an Override's
  pause, rate or connection limit.
- Automation and overrides only lower a path below its ceilings
  (`Connections`, `Rate`), never above them. An override needs a reason,
  a finite rate of at least `MinRate` and an end within `MaxOverride`;
  `Override.check` holds these rules for `Engine.Override` and
  `Restore` alike.
- Every wait of the Engine goes through `e.after` and every time through
  `e.now`, so `Engine.Clock` drives them; only session I/O deadlines use
  the system clock. A test that waits on the fake `clock` sets
  `Engine.Clock` (not `Now`) and advances it once `clock.waiting()`
  reports the waiter. Randomness goes through `Engine.shuffle` and
  `newID`, so a seeded `Engine.Rand` replays a run.
- Engine limits are per process; anything shared between processes
  belongs to the `Queue` or the caller (`Engine.Admit`); never a
  coordinator the Engine requires. `Outcome.Signal` is how a
  domain-scope signal reaches it. Fairness between destinations is
  `Queue.Claim`'s order; the Engine adds no scheduler and no busy
  deferral, which would loop items through the queue.
- Tests use reserved names (`example.com`, `example.org`, `192.0.2.0/24`)
  and talk only to `carriertest.MX` (127.0.0.1 or `MX.Dial`); an Engine
  that dials it sets `Destination: carriertest.AnyDestination`, since
  `PublicOnly` refuses both.
- Doc comments on exported identifiers; no other code comments.
