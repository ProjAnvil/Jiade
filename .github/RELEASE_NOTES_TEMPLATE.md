# vX.Y.Z

<!--
Release notes template. Modeled on the categorized notes used by large
open-source projects (Kubernetes, Vite, Grafana, React). Keep every section,
write `None.` when a section is empty. All notes are in English.

Rules:
- Lead with user-visible impact, not implementation detail.
- Link to the compare view and to the changelog.
- Group by kind: Features, Bug Fixes, Documentation, Chores.
- Call out breaking changes and upgrade steps at the top.
- List verification commands with their results.
- Never include credentials, tokens or local paths.
-->

**Release date:** YYYY-MM-DD
**Compare:** https://github.com/ProjAnvil/Jiade/compare/vX.Y.Z...vA.B.C
**Changelog:** https://github.com/ProjAnvil/Jiade/blob/main/CHANGELOG.md

## Highlights

- One or two sentences on why this release matters.

## Breaking Changes

- None.

## Features

- **`scope`:** What changed and why it matters.

## Bug Fixes

- **`scope`:** What was broken and what now happens.

## Documentation

- What was added or corrected.

## Chores

- Build, CI, packaging and housekeeping changes.

## Verification

```text
go test ./...            PASS
make policy-check        PASS
make smoke               PASS
make topology-test       N/N probes passed
```

## Upgrade Notes

- Steps an existing user must take. Write `No action required.` when none.

## Known Limitations

- Substrate or capacity limits that remain.

## Full Changelog

https://github.com/ProjAnvil/Jiade/compare/vA.B.C...vX.Y.Z

## Contributors

- @maintainer
