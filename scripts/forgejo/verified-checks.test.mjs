import assert from 'node:assert/strict'
import test from 'node:test'
import { apiRoot, verified } from './verified-checks.mjs'

function history(fold) {
  const repo = 'example/project'
  const repository = {full_name: repo}
  const before = '1'.repeat(40), after = '2'.repeat(40), old = fold ? '3'.repeat(40) : after
  const stamp = '2026-01-01T01:00:00Z'
  const pr = {number: 17, merge_base: before, base: {repo: repository, ref: 'dev', sha: before},
              head: {repo: repository, sha: old}, created_at: stamp}
  const source = {repository, event: 'pull_request', prettyref: '#17', is_fork_pull_request: false,
                  id: 41, index_in_repo: 4, workflow_id: 'ci.yml', status: 'success', stopped: stamp,
                  commit_sha: old, event_payload: JSON.stringify({pull_request: pr})}
  const event = fold ? 'pull_request' : 'push'
  const current = {...source, event, commit_sha: after, id: 42, index_in_repo: 5,
                   created: stamp, status: 'running', prettyref: fold ? '#17' : 'dev'}
  const context = 'CI / checks (pull_request)'
  const success = {context, status: 'success', target_url: '/example/project/actions/runs/4/jobs/0'}
  const job = {name: 'checks', status: 'success'}
  const payload = {repository, before, after, ref: 'refs/heads/dev', action: 'synchronized',
                   pull_request: {...pr, head: {repo: repository, sha: after}}}
  const args = {repo, event, payload, attempt: '1', workflow: 'ci.yml', context, job: job.name, position: 0}
  const tree = sha => ({sha, truncated: false, total_count: 1,
                       tree: [{path: 'src', mode: '040000', sha: 'a'.repeat(40)}]})
  const previous = tree(old)
  const pages = {
    'actions/runs?limit=20&page=1': {workflow_runs: [source, current]},
    ['commits/' + old + '/status']: {sha: old, statuses: [success]},
    'actions/runs/41/jobs': [job],
    ['git/trees/' + after]: tree(after),
    ['git/trees/' + old]: previous,
  }
  const run = () => verified(args, path => pages[path], Date.parse(stamp) + 1000)
  return {run, args, previous, source, success, job, payload}
}

test('exact push and fold on the same base use the successful job', async () => {
  for (const fold of [false, true]) {
    const h = history(fold)
    assert.equal(await h.run(), h.success.target_url)
  }
})

test('different or incomplete roots never prove a fold', async () => {
  for (const mutate of [
    h => h.previous.truncated = true,
    h => h.previous.total_count++,
    h => h.previous.tree[0].sha = 'b'.repeat(40),
    h => h.previous.tree[0].mode = '100644',
    h => h.payload.pull_request.base.sha = 'c'.repeat(40),
    h => h.payload.pull_request.number++,
  ]) {
    const h = history(true)
    mutate(h)
    assert.equal(await h.run(), undefined)
  }
})

test('manual, stale, failed, foreign or skipped runs do the work', async () => {
  for (const mutate of [
    h => h.args.event = 'workflow_dispatch',
    h => h.source.is_fork_pull_request = true,
    h => h.source.status = 'failure',
    h => h.source.stopped = '2025-12-31T00:00:00Z',
    h => h.source.event_payload = h.source.event_payload.replace('2026-01-01', '2025-12-29'),
    h => h.job.status = 'skipped',
    h => h.success.target_url += '1',
    h => h.success.status = 'pending',
    h => h.payload.ref = 'refs/heads/main',
  ]) {
    const h = history(false)
    mutate(h)
    assert.equal(await h.run(), undefined)
  }
})

test('only HTTPS root installations get an API URL', () => {
  assert.equal(apiRoot('https://example.org/'), 'https://example.org/api/v1/repos/')
  for (const url of ['https://example.org/code/', 'https://example.org/code', 'http://example.org/'])
    assert.equal(apiRoot(url), undefined)
})

test('a retry, a diverged base or missing evidence runs normal checks', async () => {
  for (const fold of [false, true]) {
    const h = history(fold)
    assert.equal(await verified(h.args, () => { throw Error('offline') }, Date.now()), undefined)
    assert.equal(await verified(h.args, () => undefined, Date.now()), undefined)
    h.args.attempt = '2'
    assert.equal(await h.run(), undefined)
    h.args.attempt = '1'
    const original = JSON.parse(h.source.event_payload)
    original.pull_request.merge_base = 'f'.repeat(40)
    h.source.event_payload = JSON.stringify(original)
    assert.equal(await h.run(), undefined)
  }
})

test('only an eligible same-repository synchronization can reuse a different head', async () => {
  for (const mutate of [
    h => h.payload.action = 'opened',
    h => h.payload.pull_request.head.repo = {full_name: 'other/project'},
    h => h.payload.pull_request.merge_base = 'f'.repeat(40),
    h => h.source.event_payload = h.source.event_payload.replace('2026-01-01', '2025-12-29'),
    h => {
      h.source.commit_sha = h.payload.after
      const original = JSON.parse(h.source.event_payload)
      original.pull_request.head.sha = h.payload.after
      h.source.event_payload = JSON.stringify(original)
    },
  ]) {
    const h = history(true)
    mutate(h)
    assert.equal(await h.run(), undefined)
  }
})
