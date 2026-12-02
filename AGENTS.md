# AGENTS.md

Instructions for coding agents working on this repository.

## Commands

- `just check`: gofmt, go vet, staticcheck, race tests, govulncheck. Run it
  before and after a change; a change is done when it passes.
- `just check-ci`: what CI runs (adds `go mod tidy -diff`).

## Layout

- `carrier.go`: package doc, `Message`, `Reply`, `Error` and its sentinel
  errors, `Refuse` (a failure the sender decides, classified as a reply).
- `session.go`: `Dialer`, `TLSMode`, `Session` (`Dial`, `Send`, `Reset`,
  `Close`), `Result`, `Refusal`, `Verify`.
- `mx.go`: `Resolver`, `MailHosts`.
- `fakemx_test.go`: `fakeMX`, a scripted SMTP server on 127.0.0.1 whose
  `reply` hook answers any command line (or `.` for the end of data) and
  can `hang`; `certificate` issues a test CA and server certificate.
- `release-please-config.json`, `.release-please-manifest.json` and
  `CHANGELOG.md` (written by the first release): the release state.
  `.github/workflows/release.yml` runs release-please on every push to
  `main`; merging its pull request tags the version.
- `research/`: local research notes, git-ignored.

## Rules

- Commit titles are Conventional Commits (`<type>(<scope>): <summary>`,
  lowercase summary, at most 80 characters) and choose the next release
  version through release-please; CI runs `just commit-check` and
  `just title-check`. Never edit `CHANGELOG.md` or
  `.release-please-manifest.json` by hand.
- Dependencies: the standard library and `github.com/afluem/*` modules.
- Every failure a caller sees is an `*Error` with its `Stage`; a reply is
  classified with `bounce.ClassifyReply`; `Temporary` is a 4xx reply or
  no reply at all.
- `Session` means another address or host may take the message now;
  setup failures (connect, greeting, EHLO, STARTTLS) always set it.
- The trace never holds the message body.
- Tests use reserved names (`example.com`, `example.org`, `192.0.2.0/24`)
  and talk only to `fakeMX` on 127.0.0.1.
- Doc comments on exported identifiers; no other code comments.
