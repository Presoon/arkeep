import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mountPage, submitForm } from '@/test/mount'
import { api } from '@/services/api'
import type { SyncGroup } from '@/types'
import SyncGroupSheet from './SyncGroupSheet.vue'

vi.mock('@/services/api', async (importActual) => ({
  ...(await importActual<typeof import('@/services/api')>()),
  api: vi.fn(),
}))

type Wrapper = Awaited<ReturnType<typeof mountPage>>['wrapper']

const group = {
  id: 'g1', name: 'Documents', paused: false, ignore_patterns: ['*.tmp', 'node_modules'], versioning_days: 14,
  members: [{ id: 'm1', agent_id: 'a1', agent_name: 'nas', role: 'hub' }],
} as unknown as SyncGroup

// mockAgents answers the agent list with agents, and saves with the group.
function mockAgents(agents: { id: string; name: string; sync_hub: boolean }[]) {
  vi.mocked(api).mockImplementation(async (url: string) =>
    url.startsWith('/api/v1/agents') ? { data: { items: agents, total: agents.length } } : { data: group })
}

async function openSheet(g: SyncGroup | null = null) {
  const { wrapper } = await mountPage(SyncGroupSheet, { props: { open: true, group: g } })
  return wrapper
}

// pickHub selects the hub agent, as the select does.
async function pickHub(wrapper: Wrapper, id: string) {
  wrapper.findAllComponents({ name: 'Select' })[0]!.vm.$emit('update:modelValue', id)
  await wrapper.vm.$nextTick()
}

function savedCall() {
  return vi.mocked(api).mock.calls.find(([, opts]) => opts?.method === 'POST' || opts?.method === 'PATCH')
}

describe('SyncGroupSheet', () => {
  beforeEach(() => {
    vi.mocked(api).mockReset()
    mockAgents([{ id: 'a1', name: 'nas', sync_hub: true }, { id: 'a2', name: 'laptop', sync_hub: false }])
  })

  it('requires a name and a hub and sends nothing', async () => {
    const wrapper = await openSheet()
    await submitForm(wrapper)

    expect(wrapper.text()).toContain('Name is required')
    expect(wrapper.text()).toContain('Select a hub agent.')
    expect(savedCall()).toBeUndefined()
  })

  it('offers only the agents that can be a hub', async () => {
    const wrapper = await openSheet()
    const items = [...new Set(wrapper.findAllComponents({ name: 'SelectItem' }).map((i) => i.props('value')))]
    expect(items).toEqual(['a1'])
    expect(wrapper.find('[data-testid="no-hub-agents"]').exists()).toBe(false)
  })

  it('explains how to start a hub when there is none', async () => {
    mockAgents([{ id: 'a2', name: 'laptop', sync_hub: false }])
    const wrapper = await openSheet()
    expect(wrapper.find('[data-testid="no-hub-agents"]').text()).toContain('ARKEEP_SYNC_HUB_ADDR')
  })

  it('creates a group with one pattern per line', async () => {
    const wrapper = await openSheet()
    await wrapper.find('#sync-group-name').setValue('Photos')
    await pickHub(wrapper, 'a1')
    await wrapper.find('#sync-group-ignore').setValue('*.tmp\n\n  .DS_Store \n')
    await wrapper.find('#sync-group-versioning').setValue('7')
    await submitForm(wrapper)

    expect(savedCall()).toEqual(['/api/v1/sync-groups', {
      method: 'POST',
      body: { name: 'Photos', hub_agent_id: 'a1', ignore_patterns: ['*.tmp', '.DS_Store'], versioning_days: 7 },
    }])
    expect(wrapper.emitted('saved')).toEqual([[group]])
    expect(wrapper.emitted('update:open')).toEqual([[false]])
  })

  it.each([
    ['#include patterns', '#sync-group-ignore', '#include other', 'Ignore patterns must not use #include'],
    ['versioning above the limit', '#sync-group-versioning', '3651', 'Must be a whole number between 0 and 3650'],
    ['empty versioning', '#sync-group-versioning', '', 'A value is required'],
    ['a long name', '#sync-group-name', 'a'.repeat(101), 'Name must not exceed 100 characters'],
  ])('rejects %s', async (_, field, value, message) => {
    const wrapper = await openSheet()
    await wrapper.find('#sync-group-name').setValue('Photos')
    await pickHub(wrapper, 'a1')
    await wrapper.find(field).setValue(value)
    await submitForm(wrapper)

    expect(wrapper.text()).toContain(message)
    expect(savedCall()).toBeUndefined()
  })

  it('edits a group without changing its hub', async () => {
    const wrapper = await openSheet(group)
    expect((wrapper.find('#sync-group-ignore').element as HTMLTextAreaElement).value).toBe('*.tmp\nnode_modules')
    expect((wrapper.find('#sync-group-hub').element as HTMLInputElement).disabled).toBe(true)

    await wrapper.find('#sync-group-versioning').setValue('0')
    await submitForm(wrapper)

    expect(savedCall()).toEqual(['/api/v1/sync-groups/g1', {
      method: 'PATCH',
      body: { name: 'Documents', ignore_patterns: ['*.tmp', 'node_modules'], versioning_days: 0 },
    }])
    expect(vi.mocked(api).mock.calls.some(([url]) => url.startsWith('/api/v1/agents'))).toBe(false)
  })
})
