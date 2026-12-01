# ADR 0014: Extend Store-pinned publisher checksums to reviewed experimental apps

- Status: accepted by the owner in the [PokeDaisy review thread](https://ampcode.com/threads/T-01a22f77-42a8-72bb-8513-9e73507899a5).
- Date: 2026-12-01
- Supersedes only ADR 0012's restriction of the `store-checksum` exception to games.

## Context

ADR 0012 lets a reviewed experimental game pin an original-publisher download that has no publisher checksum. Some apps have the same problem. PokeDaisy publishes version-pinned archives on its own site and on GitLab, with no checksum and no GitHub release. So neither a publisher checksum nor the GitHub-digest route for upstream-managed packages is available.

## Decision

An experimental package of any type may use the ADR 0012 rules: an original-publisher version-pinned HTTPS ZIP or tar.gz, a reviewer-downloaded size and SHA-256 pinned in the manifest, an archive inventory, a `publisher-download` provenance record, `store-checksum` evidence for the exact release URL, and an install warning that discloses the missing publisher checksum. The ADR 0012 URL rules still apply: non-GitHub paths contain the reviewed version and have no credentials, query or fragment; GitHub downloads belong to the declared repository.

The exception still trusts the publisher's HTTPS host at review time. It does not authenticate the publisher, waive licence, archive, runtime, network, lifecycle or data-retention review, or permit promotion beyond experimental. Every update needs a new human review and a new pinned checksum. For non-GitHub repositories, the daily update checker reports these packages for manual source review. For a GitHub-hosted package, a newer release is reported as `update-found`, and the apply step records `manual-update-review` without writing a proposal. The checker never treats `store-checksum` evidence as a publisher checksum.

ADR 0011's game rights requirements and ADR 0005's PortMaster exclusion do not change.

## Consequences

- Reviewed apps from publishers without checksums or GitHub releases can be offered as experimental installs with byte verification.
- Initial publisher compromise is not detected; the install warning must not imply otherwise.
- Non-GitHub experimental packages show as manual source review in the daily checker instead of failing the run with a metadata error.
