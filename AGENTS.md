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

A map of where things live; the doc comments are the reference.

- `carrier.go`: package doc, `Message`, `Reply`, `Error` and the
  session's sentinel errors (the others sit next to what returns them),
  `Refuse`.
- `session.go`: `Dialer`, `Session` (one SMTP connection), `Verify`;
  `replyLimit` caps each reply at `MaxReply`.
- `mx.go`: `Resolver`, `MailHosts`.
- `destination.go`: `PublicOnly`, the default of `Engine.Destination`.
- `engine.go`: `Engine`, `Queue`, `Item` and `Item.Check`, `Outcome`,
  `reasonOf`, and the delivery loop (`Run`, `Once`, `check`, `Deliver`,
  `attempt`, `session`, `record`).
- `path.go`: the run-time state of a path, a `Source.Addr` and a
  provider: `refresh`, `observe`, `admit`, `Paths`.
- `pool.go`: the sessions of each path: `sessions`, `closer`, `acquire`,
  `release`, `sweep`.
- `shaping.go`: `Classify` and `shapingRules`, `Transition`,
  `PathStatus`, `controller` (the adaptive connection limit).
- `providers.go`: `Provider`, `DefaultProviders`, and the ceilings a
  path reads (`ceiling`, `rateCeiling`, `messagesPerSession`).
- `limits.go`: `rateCtl` (GCRA), `Override` and its Engine methods,
  `limits` (what a path may do now and what binds it).
- `tlspolicy.go`: `TLSPolicy` (RFC 8461) and `TLSResult` (RFC 8460).
- `snapshot.go`: `Snapshot`, `Restore`.
- `queuetest/`: `Run`, the conformance suite of the `Queue` contract.
- `memqueue/`: the in-memory `Queue`, reference implementation of the
  contract.
- `spoolqueue/`: the durable `Queue` in a directory, standard library
  only.
- `sqlqueue/`: the `Queue` on PostgreSQL 13+, its own Go module.
- `carriertest/`: the public test harness: `MX` (a scripted SMTP server
  on 127.0.0.1 or in memory through `MX.Dial`; `NewMX` in a test,
  `StartMX` outside one), `Resolver`, `Clock`, `Recorder`,
  `Certificate`.
- Test helpers: `engine_test.go` (`memQueue`, `engine`),
  `shaping_test.go` (`newClock`, `path`), `session_test.go` (`dialer`,
  `certificate`); `scenario_test.go` runs a throttle, pause and ramp
  with no socket; `fuzz_test.go`, `bench_test.go`.
- `docs/`: the Hugo site, published by `.github/workflows/docs.yml`.
- `research/`: local research notes, git-ignored.

## Rules

### Contracts

- The root package, `memqueue`, `spoolqueue`, `carriertest` and
  `queuetest` are public API: a change keeps compatibility; before 1.0 a
  breaking one carries `!` and a `BREAKING CHANGE:` footer.
- `Outcome.Reason` values are a stored contract: add one with its row in
  the table in `docs/content/docs/concepts/outcomes.md` and a case in
  `TestEveryOutcomeSaysWhy` (a reason only a queue sets, `ReasonExpired`,
  is tested by that queue, and `ReasonBusy`, set by `Run` and `Once`
  outside `Deliver`, by `TestPerDomainKeepsASlowDomainFromTakingTheBatch`);
  never rename one. The step that decides an
  outcome before a session sets it (`deliver`); `reasonOf` derives the
  rest from `Err`.
- `Transition.Cause` values are a stored contract, as `Outcome.Reason`:
  add one with its row in `docs/content/docs/concepts/overrides.md` and
  a test; never rename one. `refresh` sets `ramp`, `pause-ended` and
  `override-expired` (it keeps the overrides that held the path,
  `pool.held`, to tell an expiry); `observe` sets `signal`; `change`
  emits one override cause per path, whether or not a limit moved;
  `sweep` sets `path-pruned`.
- `Bound`, `Class`, `Scope`, `State` and `NoteKind` values and
  `Signal.Rule` names land in stored outcomes, transitions and snapshots:
  a new one may be added, never a rename (`project/guarantees.md`).
- A change to the contract in `Queue`'s doc changes `queuetest` and
  `memqueue` in the same commit. `Harness.Expire` is optional; its
  cases skip without it, and `memqueue`'s `TestContract` sets it. A new
  case of `Run` adds, in `queuetest/queuetest_test.go`, a mutant of
  `memqueue` that breaks the rule and the subtest that must fail on it.
- A field of `controller`, `rateCtl` or `pool` that a restart must keep
  goes into `PathState` in the same change, and a field that changes
  meaning or name bumps `SnapshotVersion`; the deferral window and the GCRA
  arrival time are left out on purpose.
- The spool file format in `docs/content/docs/guides/spool-queue.md` is
  a stored contract (`FormatVersion`), as are its measured rates
  (`BenchmarkAddClaimDeliver`), updated when the write path changes.
- The table in `docs/content/docs/guides/postgres-queue.md` is a stored
  contract: a schema change is a new entry in `migrations`, bumps
  `SchemaVersion` and updates that table.

### Delivery

- Every failure a caller sees is an `*Error` with its `Stage`; a reply is
  classified with `bounce.ClassifyReply`; `Temporary` is a 4xx reply, no
  reply at all or any setup failure; a refusal `Send` decides itself
  (`ErrAddress`, `ErrBareCR`) is permanent. A reply is read by the first
  digit of its code (`Session.response`): any 2yz completes a command.
- `Session` means another address or host may take the message now;
  setup failures (connect, greeting, EHLO, STARTTLS) always set it.
  A failure without a reply once the end of data was sent never sets it:
  it wraps `ErrUnconfirmed`, ends the attempt and sets
  `Outcome.Uncertain`, since the server may have the message.
- `AttemptTimeout` bounds only the wait for a session (`acquire`); never
  cut a started transaction with a deadline, which would make a sent
  message `Uncertain`. For the same reason `Send` drops ctx's
  cancellation once the server answers `DATA` (`context.WithoutCancel`);
  only `DataTimeout` bounds the message and its reply.
- The trace never holds the message body.
- `Send` refuses a `Raw` with a bare CR (`ErrBareCR`, permanent, before
  MAIL) and changes a body with CRLF line ends only by dot stuffing,
  since it may be DKIM-signed; a bare LF goes out as CRLF.
- `deliver` checks each address with `Engine.Destination` before
  `attempt`, so a refused one opens no session and feeds no controller,
  and `Classify` gives it no signal.
- `Item.Check` is the one place that says an item can never be
  delivered (`ErrItem`): `deliver` bounces on it before `Route`, with
  `ReasonInvalid`, and the `Add` of `memqueue` and `spoolqueue` returns
  it; `sqlqueue` takes it once it requires a carrier that has it. A
  misconfiguration fails where the caller reads it: `Run` and `Once`
  return it (`check`), an error names the field to set, and a default
  that costs reputation (no HELO name) logs a warning once.
- Fetching and caching a TLS policy belong to the caller
  (`Engine.TLSPolicy`). Under an enforced policy `deliver` keeps only
  the hosts it names, `session` dials with `TLSRequired`, and `acquire`
  reuses only a verified session.

### Shaping

- Every shaping rule carries its source: a receiver's documentation URL,
  `practice` or `proposal`. A rule matches codes and provider tokens, never
  free reply text alone, except the generic "too many connections".
- A `DefaultProviders()` entry carries its `Reference` and a suffix checked
  with `dig MX` against the provider's domains; the table in
  `docs/content/docs/reference/providers.md` and its date change with it.
- `admit` takes the item's rate token after the MX lookup, which names
  the provider, and before any address lookup or session; `refund` gives
  it back when `Engine.Admit` defers.
- `Item.Force` skips only the pause and rate the Engine set after a
  signal (`limits.forced`, `admit`, `acquire`), never the rate ceiling
  or an Override's pause, rate or connection limit.
- Automation and overrides only lower a path below its ceilings
  (`Connections`, `Rate`), never above them. An override needs a reason,
  a finite rate of at least `MinRate` and an end within `MaxOverride`;
  `Override.check` holds these rules for `Engine.Override` and
  `Restore` alike.
- Engine limits are per process; anything shared between processes
  belongs to the `Queue` or the caller (`Engine.Admit`); never a
  coordinator the Engine requires. `Outcome.Signal` is how a
  domain-scope signal reaches it. Fairness between destinations is
  `Queue.Claim`'s order; the Engine adds no scheduler. Its one busy
  deferral is `Engine.PerDomain` (`handle`, `ReasonBusy`), whose
  default equals the shipped queues' per-domain cap and whose count
  drops before `Record`, so those queues never see it; no other busy
  deferral, which would loop items through the queue.
- `Run` claims once a tenth of `Batch` is free, or after `Interval` with
  any place free, so a slow item holds only its own place.

### Concurrency and time

- `Engine.mu` guards the pools: a path's limits and its sessions share
  the lock, so `acquire` checks the pause and takes a slot in one step.
  `sessions` methods return the sessions to close; the caller unlocks,
  then emits transitions and closes them through `closer`.
- Nothing that reports state waits on a server: `sweep` and `acquire`
  close sessions with QUIT in the background, so `Paths` and `Snapshot`
  return at once; `Close` waits for them, one `CommandTimeout` for all.
- Writes to overrides hold `Engine.omu`, so a `Key` is looked up and
  applied in one step. `PreviewOverride` holds it too and never calls
  `refresh`, `emit` or `newID`.
- Every wait of the Engine goes through `e.after` and every time through
  `e.now`, so `Engine.Clock` drives them; only session I/O deadlines and
  `RecordTimeout` use the system clock. A test that waits on the fake
  `clock` sets `Engine.Clock` (not `Now`) and advances it once
  `Clock.Waiting()`
  reports the waiter. Randomness goes through `Engine.shuffle` and
  `newID`, so a seeded `Engine.Rand` replays a run.
- `spoolqueue` changes no file after `Close` releases the directory
  lock (`life`, `closed`), and a deferral never brings back a deleted
  item (`entry.io`, `writing`).

### Modules and dependencies

- Dependencies: the standard library and `github.com/afluem/*` modules.
  A package that needs another (a database driver) is its own module,
  as `sqlqueue/`, listed in the justfile's `modules`.
- `sqlqueue` requires a released carrier, never a `replace`: a change
  that needs new carrier API lands in carrier first, and
  `sqlqueue/go.mod` moves to that release in a later commit. Its tests
  run on `CARRIER_TEST_DATABASE_URL`, one schema per test, skip without
  it and fail without it in CI.

### Tests

- Tests use reserved names (`example.com`, `example.org`, `192.0.2.0/24`;
  provider MX names and public addresses appear as data only) and talk only to `carriertest.MX` (127.0.0.1 or `MX.Dial`); an Engine
  that dials it sets `Destination: carriertest.AnyDestination`, since
  `PublicOnly` refuses both.
- The `dead` address of `engine_test.go`, 127.0.0.2, has no listener:
  Linux refuses and macOS times out, so a test using it sets a short
  `DialTimeout`.
- Fuzz seeds and the inputs that once failed (`testdata/fuzz/`) run with
  `just check`. Run one target longer with
  `go test -run '^$' -fuzz '^FuzzWireBody$' -fuzztime 30s .`; a failing
  input it writes to `testdata/fuzz/` is kept as a regression case.

### Releases and docs

- Commit titles are Conventional Commits (`<type>(<scope>): <summary>`,
  lowercase summary, at most 80 characters) and choose the next release
  version through release-please; CI runs `just commit-check` and
  `just title-check`. Never edit `CHANGELOG.md` or
  `.release-please-manifest.json` by hand.
- Two release-please packages: the root (`vX.Y.Z`) and `sqlqueue`
  (`sqlqueue/vX.Y.Z`, with `sqlqueue/CHANGELOG.md`), which the root
  excludes. `.github/workflows/release.yml` marks the root's release
  Latest, so a `sqlqueue` release never takes it.
- A behavior change updates the page that describes it under
  `docs/content/docs/` (`concepts/`, `guides/`, `reference/`,
  `project/`); the README stays an overview with links to the site.
  `params.llms` in `docs/hugo.yaml` feeds `llms.txt`. The module ships
  without `docs/`, so what an agent that uses carrier must know is also
  in the package doc of `carrier.go`, which changes with
  `params.llms.instructions`, and in an `Example` with `// Output:`
  (`example_test.go`), which `just check` runs. Update the site
  template with `go run github.com/gohugoio/hugo@v0.170.1 mod get -u`
  in `docs/`.
- Doc comments on declarations; no comments inside function bodies
  except a linter directive.
