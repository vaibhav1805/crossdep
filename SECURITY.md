# Security policy

crossdep reads source repos, so two promises matter most: it never writes to
the repos it scans, and it never reads secret files or stores secret values.
A way around either is a security bug.

## Reporting a vulnerability

Please don't open a public issue. Use
[GitHub's private vulnerability reporting](https://github.com/vaibhav1805/crossdep/security/advisories/new)
and include the crossdep version (`crossdep version`), what you ran, and what
was read, written or stored that shouldn't have been. You should hear back
within a week.

## Supported versions

Fixes go into the latest release.
