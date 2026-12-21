# Reusing a successful Forgejo job

Use [verified-checks.mjs](verified-checks.mjs) only for jobs that always
check the PR head, read the same tracked files in the same environment
and need no artifacts from a previous job. Use the same required job name
on every path. Keep deployment, revision identity, PR metadata and any
branch-dependent checks separate. Never make the decision itself a required
service. A missing helper or an inconclusive lookup runs the ordinary job.

The helper supports HTTPS installations at the host root only. Subpaths
fall back to normal validation. It expects the automatic job identity in
`FORGEJO_TOKEN` and the standard runner environment. Never supply personal
or automation credentials. Missing access simply disables reuse.

After checkout, run the pinned helper with Node 20 or later. Pass the
workflow filename, exact PR status context, Actions job name and zero-based
job position as arguments. Skip only the validated steps when the step
output `reuse` equals `true`. The caller must pin reviewed code and fail
back to normal checks if it cannot run. Do not grant extra permissions.

- A push to dev or main can use the previous matching PR job on the same
  revision and target, with the push's previous tip as both PR base and merge base.
- A synchronized dev PR can use its preceding successful head with the
  same base and identical root entries. Modes and all subtree IDs must
  match. This covers folding fixups. Changed bases require fresh checks.
- The most recent 20 runs must contain the evidence. Both the original
  PR creation date and the prior completion must fall within 24 hours.
  This bounds chains of folds. Dispatches, retries and new PRs run normally.

Run `node --test scripts/forgejo/verified-checks.test.mjs` from the root.
