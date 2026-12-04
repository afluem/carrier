# Contributing

The most useful report is a mail server that carrier does not talk to as
it should. Please include:

- the session trace (`Dialer.Trace`), with addresses and host names
  rewritten to `example.com` names and without the message;
- what carrier returned and what you expected, with the source for the
  expected behavior (an RFC or the receiver's documentation).

## Scope

carrier finds mail hosts and runs SMTP sessions to them. Message
composition, DKIM signing, suppression and the classification rules
belong elsewhere (the last to [bounce](https://github.com/afluem/bounce)).
New public API needs a concrete use case in the pull request.

## Development

Requirements: Go 1.26 or later and [just](https://github.com/casey/just).

```
just           # list recipes
just check     # gofmt, go vet, staticcheck, race tests, govulncheck
just check-ci  # check plus go mod tidy, as CI runs it
just bench     # benchmarks
just docs      # serve the documentation site at http://localhost:1313/carrier/
```

The Go recipes run in both library modules: the root and `sqlqueue/`, which has
its own `go.mod` so its PostgreSQL driver stays out of carrier's
dependencies. `sqlqueue`'s tests need `CARRIER_TEST_DATABASE_URL`, a
PostgreSQL 13 or later database where they create and drop one schema
per test; without it they skip, and in CI (`CI` set) they fail:

```
CARRIER_TEST_DATABASE_URL='postgres://user:pass@localhost:5432/db?sslmode=disable' just check
```

The documentation site lives in `docs/`, built on
[hugo-template](https://afluem.github.io/hugo-template/). Pages are
Markdown under `docs/content/`, and merging to `main` publishes them to
GitHub Pages.

Coding agents: see [AGENTS.md](../AGENTS.md).

## Pull requests

- One change per pull request.
- A title in [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/)
  form, for example `fix: fall back to HELO after a refused EHLO`.
- A test that fails without the change.
- The README, the docs or the godoc updated in the same pull request when behavior
  changes.

## Releases

Releases are automated with [release-please](https://github.com/googleapis/release-please).
Every push to `main` updates a release pull request that holds the next
version and its `CHANGELOG.md` section, both computed from the commit
titles since the last release. The first release is 0.1.0
(`initial-version` in `release-please-config.json`):

- `feat` raises the minor version, `fix`, `perf` and `revert` the patch version;
- before 1.0, a breaking change (`!` after the type, and a
  `BREAKING CHANGE:` footer saying how to migrate) raises the minor version;
- `docs`, `build`, `ci`, `chore`, `refactor` and `test` release nothing and
  stay out of the changelog.

Merging the release pull request tags the version. The tag is the
release: carrier is a library and ships no binaries.

`sqlqueue/` is a second Go module and a second release-please package:
a commit that touches only it releases `sqlqueue/vX.Y.Z` (its
`sqlqueue/CHANGELOG.md`), never carrier. It requires a released carrier
version, so a change that needs new carrier API is two pull requests:
carrier first, then `sqlqueue/go.mod` raised to that release. After
each release, the workflow marks the carrier release Latest again, so
the repository page and `releases/latest` never point at a `sqlqueue`
release.

Until v1.0, a minor version may change the API.
