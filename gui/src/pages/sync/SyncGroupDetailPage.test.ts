import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { mountPage, settle } from '@/test/mount'
import { useAuthStore } from '@/stores/auth'
import { api } from '@/services/api'
import type { SyncGroup, SyncGroupMember, User } from '@/types'
import SyncGroupDetailPage from './SyncGroupDetailPage.vue'

vi.mock('@/services/api', () => ({
  api: vi.fn(),
  apiErrorMessage: (_e: unknown, fallback: string) => fallback,
}))

function member(over: Partial<SyncGroupMember>): SyncGroupMember {
  return {
    id: 'm', agent_id: 'a', agent_name: 'host', agent_status: 'online', role: 'spoke', path: '/data', mode: 'sendreceive',
    bootstrapped: true, allow_existing: false, state: 'idle', error: '', need_items: 0, need_bytes: 0, global_bytes: 0,
    conflicts: 0, conflict_paths: [], hub_connected: true, status_at: null, last_synced_at: null, ...over,
  }
}

const group: SyncGroup = {
  id: 'g1', name: 'Documents', folder_id: 'f1', paused: false, ignore_patterns: ['*.tmp'], versioning_days: 30,
  created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-01T00:00:00Z',
  members: [
    member({ id: 'm1', agent_id: 'a1', agent_name: 'nas', role: 'hub', path: '' }),
    member({ id: 'm2', agent_id: 'a2', agent_name: 'laptop', state: 'syncing', need_items: 3, need_bytes: 1024 }),
    member({
      id: 'm3', agent_id: 'a3', agent_name: 'desktop', mode: 'receiveonly', conflicts: 1,
      conflict_paths: ['notes/todo.md'],
    }),
    member({ id: 'm4', agent_id: 'a4', agent_name: 'old-pc', state: 'needs_confirmation', bootstrapped: false }),
  ],
}

// mountAs mounts the page for a signed-in user of the given role.
async function mountAs(role: 'admin' | 'user') {
  vi.mocked(api).mockImplementation(async (_url: string, opts?: { method?: string }) =>
    opts?.method && opts.method !== 'PATCH' ? undefined : { data: group })
  const pinia = createPinia()
  setActivePinia(pinia)
  useAuthStore().user = { id: 'u1', email: 'jane@example.com', display_name: 'Jane', role } as User
  const { wrapper } = await mountPage(SyncGroupDetailPage, {
    pinia, props: { id: 'g1' }, stubs: { SyncGroupSheet: true, SyncMemberSheet: true },
  })
  return wrapper
}

type Wrapper = Awaited<ReturnType<typeof mountAs>>

const row = (wrapper: Wrapper, id: string) => wrapper.find(`[data-testid="member-${id}"]`)

// memberMenu opens a member's actions menu, as a keyboard user does, and
// returns the labels of its items.
async function memberMenu(wrapper: Wrapper, id: string) {
  await row(wrapper, id).find('button[aria-haspopup="menu"]').trigger('keydown', { key: 'Enter' })
  await settle()
  return wrapper.findAll('[role="menuitem"]')
}

const gets = () => vi.mocked(api).mock.calls.filter(([url, opts]) => url === '/api/v1/sync-groups/g1' && !opts)

describe('SyncGroupDetailPage', () => {
  beforeEach(() => {
    vi.mocked(api).mockReset()
  })
  afterEach(() => {
    vi.useRealTimers()
  })

  it('shows each member with its status, progress and conflicts', async () => {
    const wrapper = await mountAs('user')

    expect(wrapper.find('[data-testid="group-status"]').text()).toBe('Needs confirmation')
    expect(row(wrapper, 'm1').text()).toContain('Hub')
    expect(row(wrapper, 'm1').find('a').attributes('href')).toBe('/agents/a1')
    expect(row(wrapper, 'm2').text()).toContain('Syncing')
    expect(row(wrapper, 'm2').text()).toContain('3 files, 1.0 KB left')
    expect(row(wrapper, 'm3').text()).toContain('1 conflict')
    expect(row(wrapper, 'm3').text()).toContain('notes/todo.md')
    expect(wrapper.find('[data-testid="versioning"]').text()).toBe('30 days')
  })

  it('offers no write action to the read-only user role', async () => {
    const wrapper = await mountAs('user')
    expect(wrapper.find('[data-testid="toggle-paused"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="merge-existing"]').exists()).toBe(false)
    expect(wrapper.find('button[aria-haspopup="menu"]').exists()).toBe(false)
  })

  it('merges the existing files of a member after confirming', async () => {
    const wrapper = await mountAs('admin')
    await row(wrapper, 'm4').find('[data-testid="merge-existing"]').trigger('click')
    await settle()

    expect(wrapper.text()).toContain('.sync-conflict')
    await wrapper.find('[data-testid="confirm-member-action"]').trigger('click')
    await settle()

    expect(api).toHaveBeenCalledWith('/api/v1/sync-groups/g1/members/m4', {
      method: 'PATCH', body: { allow_existing: true },
    })
  })

  it('offers revert only to a receive-only member', async () => {
    const wrapper = await mountAs('admin')
    expect((await memberMenu(wrapper, 'm2')).map((i) => i.text())).not.toContain('Revert local changes')
    await wrapper.find('[data-testid="member-m2"] button[aria-haspopup="menu"]').trigger('keydown', { key: 'Escape' })
    await settle()

    const items = await memberMenu(wrapper, 'm3')
    await items.find((i) => i.text() === 'Revert local changes')!.trigger('click')
    await settle()
    await wrapper.find('[data-testid="confirm-member-action"]').trigger('click')
    await settle()

    expect(api).toHaveBeenCalledWith('/api/v1/sync-groups/g1/members/m3/revert', { method: 'POST' })
  })

  it('removes a member after saying its files stay', async () => {
    const wrapper = await mountAs('admin')
    const items = await memberMenu(wrapper, 'm2')
    await items.find((i) => i.text() === 'Remove')!.trigger('click')
    await settle()

    expect(wrapper.text()).toContain('Its files stay on that machine')
    await wrapper.find('[data-testid="confirm-member-action"]').trigger('click')
    await settle()

    expect(api).toHaveBeenCalledWith('/api/v1/sync-groups/g1/members/m2', { method: 'DELETE' })
  })

  it('offers no action on the hub', async () => {
    const wrapper = await mountAs('admin')
    expect(wrapper.find('[data-testid="member-m1"] button[aria-haspopup="menu"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="member-m2"] button[aria-haspopup="menu"]').exists()).toBe(true)
  })

  it('polls every 5 seconds until it is closed', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
    const wrapper = await mountAs('user')
    expect(gets()).toHaveLength(1)

    vi.advanceTimersByTime(5000)
    await flushPromises()
    expect(gets()).toHaveLength(2)

    wrapper.unmount()
    vi.advanceTimersByTime(15000)
    await flushPromises()
    expect(gets()).toHaveLength(2)
  })
})
