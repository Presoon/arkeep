import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mountPage, submitForm } from '@/test/mount'
import { api } from '@/services/api'
import type { SyncGroup, SyncGroupMember } from '@/types'
import SyncMemberSheet from './SyncMemberSheet.vue'

vi.mock('@/services/api', async (importActual) => ({
  ...(await importActual<typeof import('@/services/api')>()),
  api: vi.fn(),
}))

type Wrapper = Awaited<ReturnType<typeof mountPage>>['wrapper']

const spoke = {
  id: 'm2', agent_id: 'a2', agent_name: 'laptop', role: 'spoke', path: '/home/me/Documents', mode: 'sendreceive',
  allow_existing: false,
} as SyncGroupMember

const group = {
  id: 'g1', name: 'Documents',
  members: [{ id: 'm1', agent_id: 'a1', agent_name: 'nas', role: 'hub' }, spoke],
} as unknown as SyncGroup

const agents = [
  { id: 'a1', name: 'nas', sync_enabled: true },
  { id: 'a2', name: 'laptop', sync_enabled: true },
  { id: 'a3', name: 'desktop', sync_enabled: true },
  { id: 'a4', name: 'server', sync_enabled: false },
]

async function openSheet(member: SyncGroupMember | null = null) {
  const { wrapper } = await mountPage(SyncMemberSheet, { props: { open: true, group, member } })
  return wrapper
}

// select picks value in the index-th select (0 agent, 1 mode on create).
async function select(wrapper: Wrapper, index: number, value: string) {
  wrapper.findAllComponents({ name: 'Select' })[index]!.vm.$emit('update:modelValue', value)
  await wrapper.vm.$nextTick()
}

function savedCall() {
  return vi.mocked(api).mock.calls.find(([, opts]) => opts?.method === 'POST' || opts?.method === 'PATCH')
}

describe('SyncMemberSheet', () => {
  beforeEach(() => {
    vi.mocked(api).mockReset().mockImplementation(async (url: string) =>
      url.startsWith('/api/v1/agents') ? { data: { items: agents, total: agents.length } } : { data: group })
  })

  it('offers only sync agents that are not members yet', async () => {
    const wrapper = await openSheet()
    const items = [...new Set(wrapper.findAllComponents({ name: 'SelectItem' }).map((i) => i.props('value')))]
    expect(items).toContain('a3')
    expect(items).not.toContain('a1')
    expect(items).not.toContain('a2')
    expect(items).not.toContain('a4')
  })

  it('requires an agent and an absolute path', async () => {
    const wrapper = await openSheet()
    await wrapper.find('#sync-member-path').setValue('Documents')
    await submitForm(wrapper)

    expect(wrapper.text()).toContain('Select an agent.')
    expect(wrapper.text()).toContain('Path must be absolute')
    expect(savedCall()).toBeUndefined()
  })

  it('adds a receive-only member over an existing folder', async () => {
    const wrapper = await openSheet()
    await select(wrapper, 0, 'a3')
    await wrapper.find('#sync-member-path').setValue('C:\\Users\\me\\Documents')
    await select(wrapper, 1, 'receiveonly')
    wrapper.findComponent({ name: 'Switch' }).vm.$emit('update:modelValue', true)
    await submitForm(wrapper)

    expect(savedCall()).toEqual(['/api/v1/sync-groups/g1/members', {
      method: 'POST',
      body: { agent_id: 'a3', path: 'C:\\Users\\me\\Documents', mode: 'receiveonly', allow_existing: true },
    }])
    expect(wrapper.emitted('saved')).toEqual([[group]])
  })

  it('warns that a new path starts over, and saves it', async () => {
    const wrapper = await openSheet(spoke)
    expect((wrapper.find('#sync-member-agent').element as HTMLInputElement).disabled).toBe(true)
    expect(wrapper.find('[data-testid="path-change-warning"]').exists()).toBe(false)

    await wrapper.find('#sync-member-path').setValue('/srv/docs')
    expect(wrapper.find('[data-testid="path-change-warning"]').exists()).toBe(true)
    await submitForm(wrapper)

    expect(savedCall()).toEqual(['/api/v1/sync-groups/g1/members/m2', {
      method: 'PATCH',
      body: { path: '/srv/docs', mode: 'sendreceive', allow_existing: false },
    }])
  })

  it('does not carry the confirmation of the old folder over to a new path', async () => {
    const wrapper = await openSheet({ ...spoke, allow_existing: true })
    await wrapper.find('#sync-member-path').setValue('/srv/docs')
    await wrapper.vm.$nextTick()
    await submitForm(wrapper)

    expect(savedCall()![1]!.body).toEqual({ path: '/srv/docs', mode: 'sendreceive', allow_existing: false })
  })
})
