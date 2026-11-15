import { describe, expect, it } from 'vitest'
import type { SyncGroup, SyncGroupMember } from '@/types'
import { conflictLabel, groupLastSynced, groupSize, groupStatus, memberStatus } from './syncUtils'

function member(over: Partial<SyncGroupMember> = {}): SyncGroupMember {
  return {
    id: 'm1', agent_id: 'a1', agent_name: 'laptop', agent_status: 'online', role: 'spoke', path: '/data',
    mode: 'sendreceive', bootstrapped: true, allow_existing: false, state: 'idle', error: '', need_items: 0,
    need_bytes: 0, global_bytes: 0, conflicts: 0, conflict_paths: [], hub_connected: true, status_at: null,
    last_synced_at: null, ...over,
  }
}

function group(members: SyncGroupMember[], paused = false): SyncGroup {
  return {
    id: 'g1', name: 'Documents', folder_id: 'f1', paused, ignore_patterns: [], versioning_days: 0,
    created_at: '', updated_at: '', members,
  }
}

describe('memberStatus', () => {
  it.each([
    ['offline agent', { agent_status: 'offline', state: 'error' as const }, 'Offline'],
    ['no report yet', { state: '' as const }, 'Pending'],
    ['needs confirmation', { state: 'needs_confirmation' as const, hub_connected: false }, 'Needs confirmation'],
    ['error', { state: 'error' as const, hub_connected: false }, 'Error'],
    ['paused', { state: 'paused' as const, hub_connected: false }, 'Paused'],
    ['spoke without hub', { hub_connected: false, bootstrapped: false }, 'Hub unreachable'],
    ['first sync', { bootstrapped: false, state: 'syncing' as const }, 'Initial sync'],
    ['syncing', { state: 'syncing' as const }, 'Syncing'],
    ['scanning', { state: 'scanning' as const }, 'Syncing'],
    ['idle', {}, 'Up to date'],
    ['hub is never waiting on itself', { role: 'hub' as const, hub_connected: false, bootstrapped: false }, 'Up to date'],
  ])('%s', (_, over, want) => {
    expect(memberStatus(member(over)).label).toBe(want)
  })
})

describe('groupStatus', () => {
  it('shows the worst member', () => {
    const g = group([member({ role: 'hub' }), member({ state: 'syncing' }), member({ hub_connected: false })])
    expect(groupStatus(g).label).toBe('Hub unreachable')
  })

  it('is paused when the group is', () => {
    expect(groupStatus(group([member({ state: 'error' })], true)).label).toBe('Paused')
  })

  it('is up to date when every member is', () => {
    expect(groupStatus(group([member({ role: 'hub' }), member()])).key).toBe('up_to_date')
  })
})

describe('helpers', () => {
  it('counts conflicts', () => {
    expect(conflictLabel(member())).toBeNull()
    expect(conflictLabel(member({ conflicts: 1 }))).toBe('1 conflict')
    expect(conflictLabel(member({ conflicts: 3 }))).toBe('3 conflicts')
  })

  it('takes the size from the hub, else the largest member', () => {
    expect(groupSize(group([member({ role: 'hub', global_bytes: 10 }), member({ global_bytes: 50 })]))).toBe(10)
    expect(groupSize(group([member({ role: 'hub' }), member({ global_bytes: 50 }), member({ global_bytes: 20 })]))).toBe(50)
  })

  it('takes the latest sync of any member', () => {
    const g = group([
      member({ last_synced_at: '2026-11-01T10:00:00Z' }),
      member({ last_synced_at: '2026-11-02T10:00:00Z' }),
      member(),
    ])
    expect(groupLastSynced(g)).toBe('2026-11-02T10:00:00Z')
    expect(groupLastSynced(group([member()]))).toBeNull()
  })
})
