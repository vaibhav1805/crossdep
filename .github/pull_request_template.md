## What changes

<!-- One or two sentences. The PR title becomes the commit message, so start it
     with feat:, fix:, docs:, test:, ci:, chore: or refactor:. -->

## Evidence

<!-- For a reader change: which edges appear or disappear, and on what input.
     Paste `crossdep edge FROM TO` output where it helps. -->

## Checklist

- [ ] `make check` passes
- [ ] New or changed edges have a test, including a near miss that must not match
- [ ] Nothing reads secret files or writes to scanned repos
- [ ] Docs and pictures updated if behaviour changed (`make diagrams`)
