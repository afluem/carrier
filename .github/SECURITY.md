# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub: open the
repository's **Security** tab and choose **Report a vulnerability**. A
private report lets a fix ship before the details are public.

Include the module version, the input that triggers the problem, and what
it causes.

This is a volunteer project with no guaranteed response time. Reports are
handled as soon as a maintainer can, and fixes are released before details
are published.

## Supported versions

Only the latest release receives fixes.

## Scope

carrier reads every server reply and DNS answer as untrusted input. In
scope:

- a panic, a hang past the configured timeouts, or unbounded memory use
  on any reply;
- message bodies or server text that reach the trace, errors or logs
  beyond what the documentation says;
- a session that sends a message in clear text when the caller asked for
  TLSRequired, or accepts a certificate that does not verify for the
  host under TLSRequired.
