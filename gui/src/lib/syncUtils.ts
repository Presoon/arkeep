/**
 * Display helpers for file sync groups and their members.
 * Used by the sync pages and the agent detail page.
 */

import type { SyncGroup, SyncGroupMember } from '@/types'

export type SyncStatusKey =
    | 'offline' | 'pending' | 'needs_confirmation' | 'error' | 'paused'
    | 'hub_unreachable' | 'initial_sync' | 'syncing' | 'up_to_date'

export interface SyncStatus {
    key: SyncStatusKey
    label: string
    variant: 'secondary' | 'destructive' | 'outline'
    class: string
}

// Colours follow the job and agent statuses (jobUtils): green when done, blue
// while working, amber when waiting on someone, plain when offline.
const STATUSES: Record<SyncStatusKey, Omit<SyncStatus, 'key'>> = {
    offline: { label: 'Offline', variant: 'secondary', class: '' },
    pending: { label: 'Pending', variant: 'outline', class: 'bg-slate-500/10 text-slate-600 dark:text-slate-400 border-slate-500/20' },
    needs_confirmation: { label: 'Needs confirmation', variant: 'outline', class: 'bg-amber-500/10 text-amber-700 dark:text-amber-400 border-amber-500/20' },
    error: { label: 'Error', variant: 'destructive', class: '' },
    paused: { label: 'Paused', variant: 'outline', class: 'bg-slate-500/10 text-slate-600 dark:text-slate-400 border-slate-500/20' },
    hub_unreachable: { label: 'Hub unreachable', variant: 'outline', class: 'bg-orange-500/10 text-orange-700 dark:text-orange-400 border-orange-500/20' },
    initial_sync: { label: 'Initial sync', variant: 'outline', class: 'bg-blue-500/10 text-blue-700 dark:text-blue-400 border-blue-500/20' },
    syncing: { label: 'Syncing', variant: 'outline', class: 'bg-blue-500/10 text-blue-700 dark:text-blue-400 border-blue-500/20' },
    up_to_date: { label: 'Up to date', variant: 'outline', class: 'bg-green-500/10 text-green-700 dark:text-green-400 border-green-500/20' },
}

// Worst first: a group shows the first of these that any member has.
const SEVERITY: SyncStatusKey[] = [
    'error', 'needs_confirmation', 'hub_unreachable', 'offline', 'paused',
    'pending', 'initial_sync', 'syncing', 'up_to_date',
]

function status(key: SyncStatusKey): SyncStatus {
    return { key, ...STATUSES[key] }
}

/** The status of one member, from what its agent last reported. */
export function memberStatus(m: SyncGroupMember): SyncStatus {
    if (m.agent_status === 'offline') return status('offline')
    if (m.state === '') return status('pending') // no report from the agent yet
    if (m.state === 'needs_confirmation') return status('needs_confirmation')
    if (m.state === 'error') return status('error')
    if (m.state === 'paused') return status('paused')
    if (m.role === 'spoke' && !m.hub_connected) return status('hub_unreachable')
    if (m.role === 'spoke' && !m.bootstrapped) return status('initial_sync')
    if (m.state === 'syncing' || m.state === 'scanning') return status('syncing')
    return status('up_to_date')
}

/** The status of a group: paused, or that of its worst member. */
export function groupStatus(g: SyncGroup): SyncStatus {
    if (g.paused) return status('paused')
    const keys = new Set(g.members.map((m) => memberStatus(m).key))
    return status(SEVERITY.find((k) => keys.has(k)) ?? 'pending')
}

/** "N conflicts" when files of the member were kept as conflict copies. */
export function conflictLabel(m: SyncGroupMember): string | null {
    if (m.conflicts <= 0) return null
    return `${m.conflicts} conflict${m.conflicts === 1 ? '' : 's'}`
}

/** The size of a group's folder: as the hub sees it, else the largest member's. */
export function groupSize(g: SyncGroup): number {
    const hub = g.members.find((m) => m.role === 'hub')
    if (hub && hub.global_bytes > 0) return hub.global_bytes
    return Math.max(0, ...g.members.map((m) => m.global_bytes))
}

/** When any member last completed a sync, or null if none has. */
export function groupLastSynced(g: SyncGroup): string | null {
    const times = g.members.map((m) => m.last_synced_at).filter((t): t is string => !!t)
    return times.length ? times.reduce((a, b) => (new Date(a) > new Date(b) ? a : b)) : null
}

export function spokeCount(g: SyncGroup): number {
    return g.members.filter((m) => m.role === 'spoke').length
}

export const MODE_LABELS: Record<SyncGroupMember['mode'], string> = {
    sendreceive: 'Send & receive',
    sendonly: 'Send only',
    receiveonly: 'Receive only',
}
