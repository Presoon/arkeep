import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mountPage, settle } from '@/test/mount'
import { useAuthStore } from '@/stores/auth'
import { api } from '@/services/api'
import type { SyncGroup, SyncGroupMember, User } from '@/types'
import SyncGroupsPage from './SyncGroupsPage.vue'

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
  id: 'g1', name: 'Documents', folder_id: 'f1', paused: false, ignore_patterns: [], versioning_days: 30,
  created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-01T00:00:00Z',
  members: [
    member({ id: 'm1', agent_name: 'nas', role: 'hub', path: '', global_bytes: 2048 }),
    member({ id: 'm2', agent_name: 'laptop', state: 'error', error: 'folder path missing' }),
    member({ id: 'm3', agent_name: 'desktop' }),
  ],
}

// mountAs mounts the list for a signed-in user of the given role.
async function mountAs(role: 'admin' | 'user', groups: SyncGroup[] = [group]) {
  vi.mocked(api).mockImplementation(async (_url: string, opts?: { method?: string }) =>
    opts?.method ? undefined : { data: { items: groups, total: groups.length } })
  const pinia = createPinia()
  setActivePinia(pinia)
  useAuthStore().user = { id: 'u1', email: 'jane@example.com', display_name: 'Jane', role } as User
  const { wrapper, router } = await mountPage(SyncGroupsPage, { pinia, stubs: { SyncGroupSheet: true } })
  return { wrapper, router }
}

// openActions opens the row's actions menu, as a keyboard user does.
async function openActions(wrapper: Awaited<ReturnType<typeof mountAs>>['wrapper']) {
  await wrapper.find('button[aria-haspopup="menu"]').trigger('keydown', { key: 'Enter' })
  await settle()
}

describe('SyncGroupsPage', () => {
  beforeEach(() => {
    vi.mocked(api).mockReset()
  })

  it('lists a group with its hub, spokes, worst status and size', async () => {
    const { wrapper } = await mountAs('user')
    const row = wrapper.find('tbody tr')

    expect(row.text()).toContain('Documents')
    expect(row.text()).toContain('nas')
    expect(row.findAll('td')[2]!.text()).toBe('2')
    expect(row.find('[data-testid="group-status"]').text()).toBe('Error')
    expect(row.text()).toContain('2.0 KB')
  })

  it('opens the group from its row', async () => {
    const { wrapper, router } = await mountAs('user')
    await wrapper.find('tbody tr').trigger('click')
    expect(router.push).toHaveBeenCalledWith('/sync/g1')
  })

  it('explains file sync when there is no group', async () => {
    const { wrapper } = await mountAs('admin', [])
    expect(wrapper.text()).toContain('No sync groups yet')
    expect(wrapper.text()).toContain('Sync is not a backup')
  })

  it('offers no write action to the read-only user role', async () => {
    const { wrapper } = await mountAs('user')
    expect(wrapper.text()).not.toContain('New Sync Group')
    expect(wrapper.find('button[aria-haspopup="menu"]').exists()).toBe(false)
  })

  it('pauses a group', async () => {
    const { wrapper } = await mountAs('admin')
    await openActions(wrapper)
    await wrapper.findAll('[role="menuitem"]').find((i) => i.text() === 'Pause')!.trigger('click')
    await settle()

    expect(api).toHaveBeenCalledWith('/api/v1/sync-groups/g1', { method: 'PATCH', body: { paused: true } })
  })

  it('deletes a group after saying the files stay', async () => {
    const { wrapper } = await mountAs('admin')
    await openActions(wrapper)
    await wrapper.findAll('[role="menuitem"]').find((i) => i.text() === 'Delete')!.trigger('click')
    await settle()

    expect(wrapper.text()).toContain('No files are deleted')
    await wrapper.find('[data-testid="confirm-delete-group"]').trigger('click')
    await settle()

    expect(api).toHaveBeenCalledWith('/api/v1/sync-groups/g1', { method: 'DELETE' })
  })
})
