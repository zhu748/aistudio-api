import { request, type RequestOptions } from './client.ts'

export interface Deployment {
  target: string
  previous: string
  id?: string
  state: string
}

interface SignedCandidate {
  run_id?: number
  tag: string
  commit: string
  confirmation: string
}

export interface VersionCheck {
  native?: SignedCandidate
  head: string
  release: string
  assets: number
  release_error?: string
  reason: string
  checked_at: string
  run_id?: number
  confirmation?: string
}

export interface UpdateInfo {
  native?: {
    tag?: string
    commit?: string
    outcome?: string
    cleanup_pending?: boolean
    error?: string
  }
  mode: 'render' | 'docker' | 'standalone'
  source: 'vcs' | 'render' | 'image' | 'declared' | 'unknown' | 'conflict'
  platform: string
  commit: string
  modified: boolean
  token_set: boolean
  token_source: 'memory' | 'sealed' | 'managed' | 'unavailable'
  revision: string
  check?: VersionCheck
  pending?: Deployment
}

interface LiveDeployment {
  current: string
  live: string
  live_id: string
  busy: boolean
  deployment?: Deployment
}
function isDeployID(id: unknown): id is string {
  return typeof id === 'string' && /^dep-[a-z0-9]{8,64}$/.test(id)
}

function post<T>(path: string, data: object, options: Pick<RequestOptions, 'expectedStatus' | 'signal' | 'timeoutMs'> = {}) {
  return request<T>(`/api/updates/${path}`, {
    method: 'POST', body: JSON.stringify(data), redirect: 'error', cache: 'no-store', ...options,
  })
}

export const updatesApi = {
  local: (signal?: AbortSignal) => request<UpdateInfo>('/api/updates', { cache: 'no-store', redirect: 'error', signal }),
  check: (signal?: AbortSignal) => post<UpdateInfo>('check', {}, { timeoutMs: 90000, signal }),
  token: (token: string, revision: string) => post<UpdateInfo>('token', { token, revision }),
  async applyNative(candidate: SignedCandidate) {
    if (!candidate.confirmation || !/^[a-f0-9]{40}$/.test(candidate.commit)) throw new Error('请重新检查版本。')
    const receipt = await post<{ target: string; state: string }>('native-apply', {
      target: candidate.commit, confirmation: candidate.confirmation, accept_restart: true,
    }, { expectedStatus: 202, timeoutMs: 120000 })
    if (receipt?.target !== candidate.commit || receipt.state !== 'restarting') throw new Error('invalid restart receipt')
  },
  async apply(check: VersionCheck): Promise<Deployment> {
    if (!check.confirmation || !/^[a-f0-9]{40}$/.test(check.head)) throw new Error('请重新检查版本。')
    const receipt = await post<Deployment>('apply', {
      target: check.head, confirmation: check.confirmation, accept_ephemeral: true,
    }, { expectedStatus: 202 })
    if (receipt?.target !== check.head || !isDeployID(receipt.previous)
      || (receipt.state === 'submitted'
        ? !isDeployID(receipt.id) || receipt.id === receipt.previous
        : (receipt.state !== 'queued' && receipt.state !== 'uncertain') || receipt.id !== undefined)) {
      throw new Error('invalid deployment receipt')
    }
    return receipt
  },
  async verify(receipt: Deployment, signal?: AbortSignal) {
    const status = await post<LiveDeployment>('status', {}, { signal })
    if (status.deployment?.state === 'failed' && status.deployment.target === receipt.target
      && status.deployment.id === receipt.id) return 'failed'
    if (status.current !== receipt.target || status.live !== receipt.target || status.busy !== false
      || !isDeployID(status.live_id) || status.live_id === receipt.previous
      || (receipt.id && receipt.id !== status.live_id)) return 'pending'
    const opts = { cache: 'no-store', redirect: 'error', timeoutMs: 6000, signal } as const
    const health = await request<{ status: string }>('/healthz', opts)
    const ready = await request<{ ready: boolean }>('/api/ready', { ...opts, acceptableStatuses: [503] })
    return health.status === 'ok' && ready.ready === true ? 'healthy' : 'degraded'
  },
}
