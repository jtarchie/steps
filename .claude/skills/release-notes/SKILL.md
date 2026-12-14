---
name: release-notes
description: Write or rewrite GitHub release notes for a steps tag — inventory from schema/docs diffs, Upgrade/Added/Changed/Fixed/Security shape, Junior-PM register, and the ask-first publish recipe. Use when the user asks for release notes, a changelog for a tag, or to edit a GitHub release body.
---

# Release notes

`examples/release.yml` is the only publisher: its `release-notes` agent follows this recipe and goreleaser publishes the result, or a raw commit list when the agent failed. Notes written or rewritten by hand replace a body via `gh release edit <tag> --notes-file`. Recipe:

- **What exists:** `gh release list` vs `git tag --sort=creatordate`. A tag with no GitHub release (v0.2.0, v0.2.1 — no "Brew cask update" commit follows them) folds into the next published release, saying so in one line.
- **Inventory from diffs, not subjects:** `git diff A B -- steps.schema.json` is the DSL change list (schema == config is enforced, so add-then-revert inside a range cancels out); `git diff A B -- docs/` for CLI/daemon features, but a doc edit may be catch-up for an older feature, so `git grep <term> A` before calling it new. Then `git log --no-merges --format='%h %s' A..B` and read the BODIES of headline commits: subjects are written as invariants, bodies say the user impact and flag `(behavior change)`.
- **The first release is described from its tagged tree** (`git show v0.1.0:docs/README.md`, `:steps.schema.json`), never its log: features added and deleted before the tag are in it, and HEAD's docs describe later work.
- **Shape:** Upgrade notes first (migrations, removed fields, new required env, anything refused that loaded before), then Added, Changed, Fixed, Security. Drop refactor/test/lint/bench/ledger commits. Junior-PM register per the global rule — define jargon, say the impact. Cite issue/PR numbers.
- **Publishing is outward-facing: ask first.** Save each old body (`gh release view <tag> --json body -q .body`), keep any existing PR lines and the Full Changelog compare link.
