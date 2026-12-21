// Only for jobs whose inputs are the checkout and a fixed workflow environment.
// The caller still runs all revision, release and deployment steps.
import { execFileSync } from 'node:child_process'
import { appendFileSync, readFileSync } from 'node:fs'
import { pathToFileURL } from 'node:url'

const sha = /^[0-9a-f]{40}$/
const positive = n => Number.isSafeInteger(n) && n > 0
const fresh = (date, now) => {
  const age = now - Date.parse(date)
  return age >= 0 && age <= 86400000
}

// Some Forgejo versions echo the commit identifier as the tree identifier.
// Compare every root entry, including the hashes of the subtrees.
function entries(page, head) {
  if (page.sha !== head || page.truncated !== false || !Array.isArray(page.tree) ||
      !page.tree.length || page.total_count !== page.tree.length) return
  const paths = new Set()
  const rows = []
  for (const item of page.tree) {
    if (typeof item.path !== 'string' || !/^[ -~]+$/.test(item.path) ||
        item.path.includes('/') || paths.has(item.path) || !sha.test(item.sha) ||
        !['100644', '100755', '120000', '040000', '160000'].includes(item.mode)) return
    paths.add(item.path)
    rows.push([item.path, item.mode, item.sha])
  }
  return JSON.stringify(rows)
}

export function apiRoot(url) {
  const server = new URL(url)
  // Status paths below are relative to a root installation. Decline every
  // other configuration before constructing an authenticated request.
  if (server.protocol === 'https:' && server.pathname === '/' &&
      !server.username && !server.password && !server.search && !server.hash)
    return server.origin + '/api/v1/repos/'
}

export async function verified(args, read, now) {
  if (args.attempt !== '1') return
  try {
    return await candidate(args, read, now)
  } catch {
    // Unavailable or malformed evidence means the ordinary job must run.
    return
  }
}

async function candidate({repo, event, payload, workflow, context, job, position}, read, now) {
  const fold = event === 'pull_request'
  const pr = payload.pull_request
  const head = fold ? pr?.head?.sha : payload.after
  const base = fold ? pr?.base?.sha : payload.before
  const target = fold ? pr?.base?.ref : payload.ref?.replace(/^refs\/heads\//, '')
  if (!sha.test(head) || !sha.test(base) || !['dev', 'main'].includes(target) ||
      payload.repository?.full_name !== repo) return
  if (fold) {
    if (target !== 'dev' || payload.action !== 'synchronized' || pr.merge_base !== base ||
        !positive(pr.number) || pr.head.repo?.full_name !== repo ||
        pr.base.repo?.full_name !== repo) return
  } else if (event !== 'push' || payload.ref !== 'refs/heads/' + target) return

  // All runs must fit in this bounded history, including the current event.
  const page = await read('actions/runs?limit=20&page=1')
  const runs = page.workflow_runs.filter(r => r.workflow_id === workflow)
  if (runs.some(r => !positive(r.index_in_repo)) ||
      new Set(runs.map(r => r.index_in_repo)).size !== runs.length) return
  runs.sort((a, b) => b.index_in_repo - a.index_in_repo)
  const relevant = runs.filter(r => fold ? r.prettyref === '#' + pr.number : r.commit_sha === head)
  const [current, prior] = relevant
  if (current?.event !== event || current.commit_sha !== head ||
      current.repository?.full_name !== repo || current.is_fork_pull_request !== false ||
      !prior || prior.event !== 'pull_request' || prior.status !== 'success' ||
      prior.is_fork_pull_request !== false || prior.repository?.full_name !== repo ||
      !positive(prior.id) || !sha.test(prior.commit_sha) || !fresh(prior.stopped, now) ||
      !(Date.parse(prior.stopped) <= Date.parse(current.created))) return

  const source = JSON.parse(prior.event_payload).pull_request
  // Bound a chain of folds by the original PR creation time.
  if (!positive(source.number) || prior.prettyref !== '#' + source.number ||
      source.head.repo?.full_name !== repo || source.head.sha !== prior.commit_sha ||
      source.base.repo?.full_name !== repo || source.base.ref !== target ||
      source.base.sha !== base || source.merge_base !== base || !fresh(source.created_at, now)) return
  if (fold) {
    if (source.number !== pr.number || prior.commit_sha === head) return
    const tree = entries(await read('git/trees/' + head), head)
    if (!tree || tree !== entries(await read('git/trees/' + prior.commit_sha), prior.commit_sha)) return
  }

  const path = '/' + repo + '/actions/runs/' + prior.index_in_repo + '/jobs/' + position
  const status = await read('commits/' + prior.commit_sha + '/status')
  const matches = status.statuses.filter(s => s.context === context)
  if (status.sha !== prior.commit_sha || matches.length !== 1 ||
      matches[0].status !== 'success' || matches[0].target_url !== path) return
  const jobs = await read('actions/runs/' + prior.id + '/jobs')
  const results = jobs.filter(j => j.name === job)
  if (results.length === 1 && results[0].status === 'success') return path
}

async function main() {
  const env = process.env
  let proof
  try {
    const repo = env.GITHUB_REPOSITORY
    const api = apiRoot(env.GITHUB_SERVER_URL)
    if (!api || !env.FORGEJO_TOKEN ||
        !/^[\w.-]+\/[\w.-]+$/.test(repo) || repo.includes('..')) return
    const signal = AbortSignal.timeout(5000)
    const read = async path => {
      const response = await fetch(api + repo + '/' + path, {
        signal, redirect: 'error', headers: {Authorization: 'token ' + env.FORGEJO_TOKEN},
      })
      if (!response.ok) throw Error('unavailable')
      return response.json()
    }
    const [workflow, context, job, position] = process.argv.slice(2)
    if (!workflow || !context || !job || !/^\d+$/.test(position)) return
    const payload = JSON.parse(readFileSync(env.GITHUB_EVENT_PATH, 'utf8'))
    const head = env.GITHUB_EVENT_NAME === 'pull_request' ? payload.pull_request?.head?.sha : payload.after
    if (execFileSync('git', ['rev-parse', 'HEAD'], {encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore']}).trim() !== head) return
    proof = await verified({repo, event: env.GITHUB_EVENT_NAME, attempt: env.GITHUB_RUN_ATTEMPT, payload,
                            workflow, context, job, position}, read, Date.now())
  } catch {
    // The normal job handles unavailable, incomplete or malformed evidence.
  }
  if (proof) {
    console.log('Reusing verified checks from ' + proof)
    appendFileSync(env.GITHUB_OUTPUT, 'reuse=true\n')
  } else {
    console.log('Running checks without reuse.')
  }
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) await main()
