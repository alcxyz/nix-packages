# ADR-0009: Devlog attribution and gap-fill deduplication

**Status:** Accepted
**Date:** 2026-10-14, updated 2026-11-05, 2026-12-15, 2026-12-16 and 2026-12-27
**History:** [replaced text](archive/0009-devlog-attribution-and-gap-fill-history.md)
**Applies to:** `tools/devlog/`

## Context

Expanded Forgejo pushes can contain other accounts' work. Daily entries also
record reported commit SHAs, but reading only earlier entries lets a missing
older day repeat commits already reported on a later day.
[Issue #481](https://git.alc.xyz/alcxyz/nix-packages/issues/481) proposed options
for both cases; the user approved the following policies before implementation.

## Decision

- Activity counts when the user or an account acting for them performed it.
  `-forgejo-user` lists the Forgejo accounts, such as the user and their agent
  accounts, whose feeds are read and combined; `-github-app` names a GitHub
  App, such as an agent identity, whose pull requests and issues count as the
  user's. Agent commits keep the user's identity, so commit search stays on the
  user. The Forgejo token must be able to read every listed account's private
  activity: Forgejo answers a caller that cannot with the public events only,
  and no error, so the entry would silently miss private work.
- For expanded pushes, keep commits whose linked Forgejo author is one of the
  configured accounts, or whose author is not linked to an account. Drop commits
  linked to other authors, regardless of who committed or pushed them. Unlinked
  authors remain eligible because the user's author email may be unlinked.
- Keep the existing 30-day backward deduplication window and also read every
  existing later daily entry's reported-commit record. Exclude the date being
  generated. The first written entry retains the commit, even if a gap filled
  later has an earlier date; existing entries are not rewritten.
- Every configured activity source is required. GitHub searches paginate and
  reject incomplete results, missing completeness metadata and totals beyond
  the search limit. Forgejo push expansion must retrieve the whole push before
  attribution filtering, up to 2000 commits. A truncated response fails the
  daily generation instead of persisting a partial day. A complete expansion
  that filters out all commits is still a successful empty result.
- A push of more than 2000 commits imports another project's history, whose
  authors have no account and would all count as the user's. Forgejo also reads
  the whole range before it answers, which timed out and held back every later
  day. Such a push contributes its head alone, and the run logs how many
  commits it left out. Own commits below the head are lost to the devlog.
- Forgejo compares from the merge base. After a force push the range can so hold
  commits that the overwritten base had already. When it lists more commits than
  were pushed, only those that the head has and the base does not are read.
- Forgejo prunes commits that a force push or rebase left unreachable, so a
  push's compare range can stop resolving. When it answers 404 while the
  repository is readable, a push whose head remains overwrote a base that is
  gone, and its commits are the newest ones from the head, as for an initial
  push. A push whose head is gone too was superseded, such as a review branch
  folded before its merge. It contributes no commits: the few the feed listed
  have no linked author to filter on, and the merged versions appear in the
  later push that landed them. An unreadable repository still fails the day.
- A commit whose diff Forgejo no longer holds, while its repository is still
  readable, is listed with its message and marked as having no diff instead of
  failing the day. Forgejo prunes commits that a force push or rebase left
  unreachable, such as review fixups folded before a merge, so retrying could
  never fetch them and a gap fill of older days could never succeed. Any other
  diff error, including a repository the token cannot read, still fails it.

## Alternatives considered

- Read only the user's own feed and searches. Agents push, open pull requests
  and file issues as their own accounts, so their work for the user was missing
  from the devlog.

- Require every author to be linked to the configured user. This would discard
  the user's work committed with an unlinked email.
- Retain every expanded commit because the user pushed it. This attributes
  collaborator and bot work to the user and spends the diff budget on it.
- Read only the next 30 days. This leaves older gap fills vulnerable to
  duplicates outside that forward window.
- Move previously reported work to the earliest date. This would rewrite
  existing daily and weekly entries and change the established append policy.

## Consequences

Unlinked authors can still include work by others; their identity is unknown.
Gap fills read more existing entries as the journal grows, but avoid rewriting
published history. Deduplication remains based on commit SHA across sources.

Source outages or unavailable history leave a day unwritten for a later retry.
