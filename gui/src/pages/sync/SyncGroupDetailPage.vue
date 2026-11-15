<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useRouter } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import {
    Table,
    TableBody,
    TableCell,
    TableHead,
    TableHeader,
    TableRow,
} from '@/components/ui/table'
import {
    DropdownMenu,
    DropdownMenuContent,
    DropdownMenuItem,
    DropdownMenuSeparator,
    DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import {
    AlertDialog,
    AlertDialogAction,
    AlertDialogCancel,
    AlertDialogContent,
    AlertDialogDescription,
    AlertDialogFooter,
    AlertDialogHeader,
    AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import {
    ArrowLeft,
    RefreshCw,
    PencilLine,
    Trash2,
    Pause,
    Play,
    Plus,
    MoreHorizontal,
    ScanSearch,
    Undo2,
    FolderInput,
    Monitor,
} from '@lucide/vue'
import { api, apiErrorMessage } from '@/services/api'
import type { ApiResponse, SyncGroup, SyncGroupMember } from '@/types'
import { formatBytes, formatDate } from '@/lib/jobUtils'
import { conflictLabel, groupSize, groupStatus, memberStatus, MODE_LABELS, spokeCount } from '@/lib/syncUtils'
import SyncGroupSheet from '@/components/sync/SyncGroupSheet.vue'
import SyncMemberSheet from '@/components/sync/SyncMemberSheet.vue'

// The route passes the group id as a prop.
const props = defineProps<{ id: string }>()

const router = useRouter()
const authStore = useAuthStore()
const groupId = props.id

// There is no WebSocket topic for sync: poll while the page is open.
const POLL_INTERVAL_MS = 5000

// How many conflicting paths a member lists before summarising the rest.
const MAX_CONFLICT_PATHS = 5

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

const group = ref<SyncGroup | null>(null)
const loading = ref(true)
const refreshing = ref(false)
const error = ref<string | null>(null)

const status = computed(() => (group.value ? groupStatus(group.value) : null))
const hub = computed(() => group.value?.members.find((m) => m.role === 'hub') ?? null)

const editSheetOpen = ref(false)
const memberSheetOpen = ref(false)
const editingMember = ref<SyncGroupMember | null>(null)

const deleteDialogOpen = ref(false)
const deleteLoading = ref(false)
const pauseLoading = ref(false)

// One confirmation dialog serves the member actions that need one.
type MemberAction = 'remove' | 'revert' | 'merge'
const memberAction = ref<{ kind: MemberAction; member: SyncGroupMember } | null>(null)
const memberActionOpen = ref(false)
const memberActionLoading = ref(false)

// ---------------------------------------------------------------------------
// Data fetching
// ---------------------------------------------------------------------------

// fetchGroup reloads the group. Only the first load shows skeletons; later
// ones (polling, after an action) update the page in place.
async function fetchGroup() {
    refreshing.value = true
    try {
        const res = await api<ApiResponse<SyncGroup>>(`/api/v1/sync-groups/${groupId}`)
        group.value = res.data
        error.value = null
    } catch (e) {
        error.value = apiErrorMessage(e, 'Failed to load sync group')
    } finally {
        loading.value = false
        refreshing.value = false
    }
}

let pollTimer: ReturnType<typeof setInterval> | null = null

// ---------------------------------------------------------------------------
// Group actions
// ---------------------------------------------------------------------------

async function togglePaused() {
    if (!group.value) return
    pauseLoading.value = true
    try {
        const res = await api<ApiResponse<SyncGroup>>(`/api/v1/sync-groups/${groupId}`, {
            method: 'PATCH',
            body: { paused: !group.value.paused },
        })
        group.value = res.data
    } catch (e) {
        error.value = apiErrorMessage(e, `Failed to ${group.value.paused ? 'resume' : 'pause'} sync group`)
    } finally {
        pauseLoading.value = false
    }
}

async function confirmDelete() {
    deleteLoading.value = true
    try {
        await api(`/api/v1/sync-groups/${groupId}`, { method: 'DELETE' })
        router.push('/sync')
    } catch (e) {
        error.value = apiErrorMessage(e, 'Failed to delete sync group')
    } finally {
        deleteLoading.value = false
        deleteDialogOpen.value = false
    }
}

function onSaved(saved: SyncGroup) {
    group.value = saved
}

// ---------------------------------------------------------------------------
// Member actions
// ---------------------------------------------------------------------------

function openAddMember() {
    editingMember.value = null
    memberSheetOpen.value = true
}

function openEditMember(m: SyncGroupMember) {
    editingMember.value = m
    memberSheetOpen.value = true
}

async function rescan(m: SyncGroupMember) {
    try {
        await api(`/api/v1/sync-groups/${groupId}/members/${m.id}/rescan`, { method: 'POST' })
        await fetchGroup()
    } catch (e) {
        error.value = apiErrorMessage(e, `Failed to rescan ${m.agent_name}`)
    }
}

async function confirmMemberAction() {
    if (!memberAction.value) return
    const { kind, member } = memberAction.value
    const base = `/api/v1/sync-groups/${groupId}/members/${member.id}`
    memberActionLoading.value = true
    try {
        if (kind === 'remove') await api(base, { method: 'DELETE' })
        if (kind === 'revert') await api(`${base}/revert`, { method: 'POST' })
        if (kind === 'merge') await api(base, { method: 'PATCH', body: { allow_existing: true } })
        await fetchGroup()
    } catch (e) {
        const verb = { remove: 'remove', revert: 'revert', merge: 'merge the files of' }[kind]
        error.value = apiErrorMessage(e, `Failed to ${verb} ${member.agent_name}`)
    } finally {
        memberActionLoading.value = false
        memberActionOpen.value = false
    }
}

function openMemberAction(kind: MemberAction, member: SyncGroupMember) {
    memberAction.value = { kind, member }
    memberActionOpen.value = true
}

const memberActionCopy = computed(() => {
    switch (memberAction.value?.kind) {
        case 'remove': return { title: 'Remove member?', confirm: 'Remove', busy: 'Removing…' }
        case 'revert': return { title: 'Revert local changes?', confirm: 'Revert', busy: 'Reverting…' }
        default: return { title: 'Merge existing files?', confirm: 'Merge files', busy: 'Merging…' }
    }
})

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function isSyncing(m: SyncGroupMember): boolean {
    const key = memberStatus(m).key
    return (key === 'syncing' || key === 'initial_sync') && m.need_items > 0
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

onMounted(async () => {
    await fetchGroup()
    pollTimer = setInterval(fetchGroup, POLL_INTERVAL_MS)
})

onUnmounted(() => {
    if (pollTimer) clearInterval(pollTimer)
})
</script>

<template>
    <div class="flex flex-col gap-6 p-6">

        <!-- ── Header ─────────────────────────────────────────────────────── -->
        <div class="flex items-start justify-between gap-4">
            <div class="flex items-center gap-3">
                <Button variant="ghost" size="icon" aria-label="Back to file sync" @click="router.push('/sync')">
                    <ArrowLeft class="w-4 h-4" />
                </Button>
                <div>
                    <div v-if="loading" class="flex flex-col gap-1.5">
                        <Skeleton class="w-48 h-6" />
                        <Skeleton class="w-32 h-4" />
                    </div>
                    <template v-else-if="group && status">
                        <div class="flex items-center gap-2.5 flex-wrap">
                            <h1 class="text-2xl font-semibold tracking-tight">{{ group.name }}</h1>
                            <Badge data-testid="group-status" :variant="status.variant" :class="status.class">
                                {{ status.label }}
                            </Badge>
                        </div>
                        <p class="mt-0.5 text-sm text-muted-foreground">
                            Hub: <span class="font-medium text-foreground">{{ hub?.agent_name ?? '—' }}</span>
                            · {{ spokeCount(group) }} spoke{{ spokeCount(group) === 1 ? '' : 's' }}
                        </p>
                    </template>
                </div>
            </div>

            <!-- Actions -->
            <div v-if="!loading && group" class="flex items-center gap-2">
                <Button variant="outline" size="icon" aria-label="Refresh" :disabled="refreshing" @click="fetchGroup">
                    <RefreshCw class="w-4 h-4" :class="{ 'animate-spin': refreshing }" />
                </Button>
                <Button v-if="authStore.isAdmin" variant="outline" size="sm" data-testid="toggle-paused"
                    :disabled="pauseLoading" @click="togglePaused">
                    <Play v-if="group.paused" class="w-4 h-4 mr-1.5" />
                    <Pause v-else class="w-4 h-4 mr-1.5" />
                    {{ group.paused ? 'Resume' : 'Pause' }}
                </Button>
                <Button v-if="authStore.isAdmin" variant="outline" size="sm" @click="editSheetOpen = true">
                    <PencilLine class="w-4 h-4 mr-1.5" />
                    Edit
                </Button>
                <Button v-if="authStore.isAdmin" variant="outline" size="sm"
                    class="text-destructive hover:text-destructive border-destructive/30 hover:bg-destructive/5"
                    @click="deleteDialogOpen = true">
                    <Trash2 class="w-4 h-4 mr-1.5" />
                    Delete
                </Button>
            </div>
        </div>

        <!-- Error banner -->
        <Alert v-if="error" variant="destructive">
            <AlertDescription>{{ error }}</AlertDescription>
        </Alert>

        <Alert v-if="group?.paused" class="border-amber-500/30 bg-amber-500/5 text-amber-600 dark:text-amber-400">
            <AlertDescription>
                This group is paused: no machine sends or receives changes until you resume it.
            </AlertDescription>
        </Alert>

        <!-- ── Info cards ──────────────────────────────────────────────────── -->
        <div v-if="loading" class="grid grid-cols-2 gap-4 sm:grid-cols-3">
            <div v-for="n in 3" :key="n" class="p-4 border rounded-md">
                <Skeleton class="w-16 h-3 mb-2" />
                <Skeleton class="w-24 h-4" />
            </div>
        </div>
        <div v-else-if="group" class="grid grid-cols-2 gap-4 sm:grid-cols-3">
            <div class="p-4 border rounded-md">
                <p class="text-xs text-muted-foreground uppercase tracking-wide mb-1">Size</p>
                <p class="text-sm font-medium">{{ groupSize(group) > 0 ? formatBytes(groupSize(group)) : '—' }}</p>
            </div>
            <div class="p-4 border rounded-md">
                <p class="text-xs text-muted-foreground uppercase tracking-wide mb-1">Old Versions Kept</p>
                <p class="text-sm font-medium" data-testid="versioning">
                    {{ group.versioning_days > 0 ? `${group.versioning_days} day${group.versioning_days === 1 ? '' : 's'}` : 'Off' }}
                </p>
            </div>
            <div class="p-4 border rounded-md">
                <p class="text-xs text-muted-foreground uppercase tracking-wide mb-1">Created</p>
                <p class="text-sm font-medium">{{ formatDate(group.created_at) }}</p>
            </div>
        </div>

        <!-- ── Ignore patterns ─────────────────────────────────────────────── -->
        <div v-if="!loading && group" class="border rounded-md p-4 flex flex-col gap-3">
            <h2 class="text-sm font-semibold">Ignore Patterns</h2>
            <p v-if="group.ignore_patterns.length === 0" class="text-sm text-muted-foreground">
                Every file in the folder is synced.
            </p>
            <ul v-else class="flex flex-wrap gap-1.5">
                <li v-for="p in group.ignore_patterns" :key="p">
                    <Badge variant="outline" class="font-mono font-normal">{{ p }}</Badge>
                </li>
            </ul>
        </div>

        <!-- ── Members ─────────────────────────────────────────────────────── -->
        <div class="flex flex-col gap-3">
            <div class="flex items-center justify-between">
                <h2 class="text-sm font-semibold">Members</h2>
                <Button v-if="authStore.isAdmin && group" variant="outline" size="sm" @click="openAddMember">
                    <Plus class="w-4 h-4 mr-1.5" />
                    Add Member
                </Button>
            </div>

            <div class="border rounded-md overflow-x-auto">
                <Table>
                    <TableHeader>
                        <TableRow>
                            <TableHead>Agent</TableHead>
                            <TableHead>Role</TableHead>
                            <TableHead>Folder</TableHead>
                            <TableHead>Mode</TableHead>
                            <TableHead>Status</TableHead>
                            <TableHead>Last Synced</TableHead>
                            <TableHead class="w-13" />
                        </TableRow>
                    </TableHeader>
                    <TableBody>
                        <!-- Loading -->
                        <template v-if="loading">
                            <TableRow v-for="n in 3" :key="n">
                                <TableCell v-for="col in 7" :key="col">
                                    <Skeleton class="w-full h-4" />
                                </TableCell>
                            </TableRow>
                        </template>

                        <template v-else-if="group">
                            <TableRow v-for="m in group.members" :key="m.id" :data-testid="`member-${m.id}`">
                                <TableCell class="font-medium">
                                    <RouterLink :to="`/agents/${m.agent_id}`" class="hover:underline">
                                        {{ m.agent_name }}
                                    </RouterLink>
                                </TableCell>
                                <TableCell>
                                    <Badge :variant="m.role === 'hub' ? 'default' : 'outline'" class="font-normal">
                                        {{ m.role === 'hub' ? 'Hub' : 'Spoke' }}
                                    </Badge>
                                </TableCell>
                                <TableCell class="text-sm font-mono">
                                    <span v-if="m.role === 'hub'" class="font-sans text-muted-foreground">Encrypted copy</span>
                                    <span v-else>{{ m.path }}</span>
                                </TableCell>
                                <TableCell class="text-sm text-muted-foreground">
                                    {{ m.role === 'hub' ? '—' : MODE_LABELS[m.mode] }}
                                </TableCell>
                                <TableCell>
                                    <div class="flex flex-col items-start gap-1.5">
                                        <div class="flex flex-wrap items-center gap-1.5">
                                            <Badge :variant="memberStatus(m).variant" :class="memberStatus(m).class">
                                                {{ memberStatus(m).label }}
                                            </Badge>
                                            <Badge v-if="conflictLabel(m)" variant="outline"
                                                class="bg-amber-500/10 text-amber-700 dark:text-amber-400 border-amber-500/20">
                                                {{ conflictLabel(m) }}
                                            </Badge>
                                        </div>
                                        <p v-if="isSyncing(m)" class="text-xs text-muted-foreground tabular-nums">
                                            {{ m.need_items }} file{{ m.need_items === 1 ? '' : 's' }},
                                            {{ formatBytes(m.need_bytes) }} left
                                        </p>
                                        <p v-if="m.error" class="text-xs text-destructive max-w-xs wrap-break-word">{{ m.error }}</p>
                                        <div v-if="m.conflict_paths.length" class="text-xs text-muted-foreground">
                                            <p>Kept as <code>.sync-conflict</code> copies:</p>
                                            <ul class="mt-0.5 list-disc pl-4 font-mono">
                                                <li v-for="p in m.conflict_paths.slice(0, MAX_CONFLICT_PATHS)" :key="p" class="break-all">{{ p }}</li>
                                            </ul>
                                            <p v-if="m.conflict_paths.length > MAX_CONFLICT_PATHS">
                                                and {{ m.conflict_paths.length - MAX_CONFLICT_PATHS }} more
                                            </p>
                                        </div>
                                        <Button v-if="authStore.isAdmin && m.state === 'needs_confirmation'" size="sm"
                                            data-testid="merge-existing" @click="openMemberAction('merge', m)">
                                            <FolderInput class="w-4 h-4 mr-1.5" />
                                            Merge existing files
                                        </Button>
                                    </div>
                                </TableCell>
                                <TableCell class="text-sm text-muted-foreground">
                                    {{ formatDate(m.last_synced_at) }}
                                </TableCell>
                                <TableCell>
                                    <!-- The hub is fixed for the life of the group and has nothing to act on. -->
                                    <DropdownMenu v-if="authStore.isAdmin && m.role === 'spoke'">
                                        <DropdownMenuTrigger as-child>
                                            <Button variant="ghost" size="icon" class="w-8 h-8">
                                                <MoreHorizontal class="w-4 h-4" />
                                                <span class="sr-only">Open actions</span>
                                            </Button>
                                        </DropdownMenuTrigger>
                                        <DropdownMenuContent align="end">
                                            <DropdownMenuItem @click="rescan(m)">
                                                <ScanSearch class="w-4 h-4 mr-2" />
                                                Rescan
                                            </DropdownMenuItem>
                                            <DropdownMenuItem v-if="m.mode === 'receiveonly'"
                                                @click="openMemberAction('revert', m)">
                                                <Undo2 class="w-4 h-4 mr-2" />
                                                Revert local changes
                                            </DropdownMenuItem>
                                            <DropdownMenuItem @click="openEditMember(m)">
                                                <PencilLine class="w-4 h-4 mr-2" />
                                                Edit
                                            </DropdownMenuItem>
                                            <DropdownMenuSeparator />
                                            <DropdownMenuItem class="text-destructive focus:text-destructive"
                                                @click="openMemberAction('remove', m)">
                                                <Trash2 class="w-4 h-4 mr-2" />
                                                Remove
                                            </DropdownMenuItem>
                                        </DropdownMenuContent>
                                    </DropdownMenu>
                                </TableCell>
                            </TableRow>

                            <!-- Only the hub so far -->
                            <TableRow v-if="spokeCount(group) === 0">
                                <TableCell colspan="7">
                                    <div class="flex flex-col items-center justify-center gap-3 py-12 text-center">
                                        <div class="p-3 rounded-full bg-muted">
                                            <Monitor class="w-6 h-6 text-muted-foreground" />
                                        </div>
                                        <div>
                                            <p class="font-medium text-sm">No machines sync this folder yet</p>
                                            <p class="mt-1 text-xs text-muted-foreground">
                                                Add a member to choose a machine and the folder it keeps in sync.
                                            </p>
                                        </div>
                                    </div>
                                </TableCell>
                            </TableRow>
                        </template>
                    </TableBody>
                </Table>
            </div>
            <p class="text-xs text-muted-foreground">Updated every 5 seconds while this page is open.</p>
        </div>

    </div>

    <!-- Edit sheet -->
    <SyncGroupSheet v-if="group" :group="group" :open="editSheetOpen"
        @update:open="editSheetOpen = $event" @saved="onSaved" />

    <!-- Member sheet -->
    <SyncMemberSheet v-if="group" :group="group" :member="editingMember" :open="memberSheetOpen"
        @update:open="memberSheetOpen = $event" @saved="onSaved" />

    <!-- Member action dialog -->
    <AlertDialog :open="memberActionOpen" @update:open="memberActionOpen = $event">
        <AlertDialogContent>
            <AlertDialogHeader>
                <AlertDialogTitle>{{ memberActionCopy.title }}</AlertDialogTitle>
                <AlertDialogDescription>
                    <span v-if="memberAction?.kind === 'remove'">
                        <strong>{{ memberAction.member.agent_name }}</strong> stops syncing this folder. Its files
                        stay on that machine as they are now, and the other members keep theirs.
                    </span>
                    <span v-else-if="memberAction?.kind === 'revert'">
                        Changes made on <strong>{{ memberAction.member.agent_name }}</strong> since its last sync are
                        discarded, and its folder is made the same as the rest of the group again. Files added there
                        are deleted, and files changed there are restored. This cannot be undone.
                    </span>
                    <span v-else-if="memberAction?.kind === 'merge'">
                        The folder on <strong>{{ memberAction.member.agent_name }}</strong> already contains files.
                        They are uploaded to every member of the group. Where a file with the same name differs, both
                        versions are kept and one is renamed to a <code>.sync-conflict</code> copy. Nothing is deleted.
                    </span>
                </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
                <AlertDialogCancel :disabled="memberActionLoading">Cancel</AlertDialogCancel>
                <AlertDialogAction data-testid="confirm-member-action" :disabled="memberActionLoading"
                    :class="memberAction?.kind === 'merge' ? '' : 'bg-destructive text-destructive-foreground hover:bg-destructive/90'"
                    @click="confirmMemberAction">
                    {{ memberActionLoading ? memberActionCopy.busy : memberActionCopy.confirm }}
                </AlertDialogAction>
            </AlertDialogFooter>
        </AlertDialogContent>
    </AlertDialog>

    <!-- Delete dialog -->
    <AlertDialog :open="deleteDialogOpen" @update:open="deleteDialogOpen = $event">
        <AlertDialogContent>
            <AlertDialogHeader>
                <AlertDialogTitle>Delete sync group?</AlertDialogTitle>
                <AlertDialogDescription>
                    <span v-if="group">
                        <strong>{{ group.name }}</strong> will be deleted and its machines stop syncing.
                        No files are deleted: every machine keeps its copy of the folder as it is now, and the hub
                        keeps its encrypted copy until you remove it yourself.
                    </span>
                </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
                <AlertDialogCancel :disabled="deleteLoading">Cancel</AlertDialogCancel>
                <AlertDialogAction class="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                    :disabled="deleteLoading" @click="confirmDelete">
                    {{ deleteLoading ? 'Deleting…' : 'Delete' }}
                </AlertDialogAction>
            </AlertDialogFooter>
        </AlertDialogContent>
    </AlertDialog>
</template>
