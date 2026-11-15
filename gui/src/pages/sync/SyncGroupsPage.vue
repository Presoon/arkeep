<script setup lang="ts">
import { ref, onMounted, computed } from 'vue'
import { useRouter } from 'vue-router'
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
    Plus,
    RefreshCw,
    MoreHorizontal,
    Pause,
    Play,
    Trash2,
    FolderSync,
} from '@lucide/vue'
import { formatBytes, formatDate } from '@/lib/jobUtils'
import { groupLastSynced, groupSize, groupStatus, spokeCount } from '@/lib/syncUtils'
import { api, apiErrorMessage } from '@/services/api'
import { useAuthStore } from '@/stores/auth'
import type { ApiResponse, PaginatedResponse, SyncGroup } from '@/types'
import SyncGroupSheet from '@/components/sync/SyncGroupSheet.vue'

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

const router = useRouter()
const authStore = useAuthStore()

const groups = ref<SyncGroup[]>([])
const total = ref(0)
const loading = ref(true)
const error = ref<string | null>(null)

const page = ref(1)
const pageSize = 50
const offset = computed(() => (page.value - 1) * pageSize)
const totalPages = computed(() => Math.ceil(total.value / pageSize))

const sheetOpen = ref(false)

const deleteDialogOpen = ref(false)
const groupToDelete = ref<SyncGroup | null>(null)
const deleteLoading = ref(false)

function hubName(g: SyncGroup): string {
    return g.members.find((m) => m.role === 'hub')?.agent_name ?? '—'
}

// ---------------------------------------------------------------------------
// Data fetching
// ---------------------------------------------------------------------------

async function fetchGroups() {
    loading.value = true
    error.value = null
    try {
        const res = await api<ApiResponse<PaginatedResponse<SyncGroup>>>(`/api/v1/sync-groups?limit=${pageSize}&offset=${offset.value}`)
        groups.value = res.data.items
        total.value = res.data.total
    } catch (e) {
        error.value = apiErrorMessage(e, 'Failed to load sync groups')
    } finally {
        loading.value = false
    }
}

async function goToPage(p: number) {
    if (p < 1 || p > totalPages.value) return
    page.value = p
    await fetchGroups()
}

// A new group has no members yet: open it to add them.
function onCreated(group: SyncGroup) {
    router.push(`/sync/${group.id}`)
}

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------

async function togglePaused(g: SyncGroup) {
    error.value = null
    try {
        await api(`/api/v1/sync-groups/${g.id}`, { method: 'PATCH', body: { paused: !g.paused } })
        await fetchGroups()
    } catch (e) {
        error.value = apiErrorMessage(e, `Failed to ${g.paused ? 'resume' : 'pause'} "${g.name}"`)
    }
}

function openDeleteDialog(g: SyncGroup) {
    groupToDelete.value = g
    deleteDialogOpen.value = true
}

async function confirmDelete() {
    if (!groupToDelete.value) return
    deleteLoading.value = true
    try {
        await api(`/api/v1/sync-groups/${groupToDelete.value.id}`, { method: 'DELETE' })
        deleteDialogOpen.value = false
        groupToDelete.value = null
        if (groups.value.length === 1 && page.value > 1) {
            page.value--
        }
        await fetchGroups()
    } catch (e) {
        error.value = apiErrorMessage(e, 'Failed to delete sync group')
    } finally {
        deleteLoading.value = false
    }
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

onMounted(fetchGroups)
</script>

<template>
    <div class="flex flex-col gap-6 p-6">

        <!-- Header -->
        <div class="flex items-center justify-between">
            <div>
                <h1 class="text-2xl font-semibold tracking-tight">File Sync</h1>
                <p class="mt-1 text-sm text-muted-foreground">
                    Keep folders in sync between your machines through a hub.
                </p>
            </div>
            <div class="flex items-center gap-2">
                <Button variant="outline" size="icon" aria-label="Refresh" :disabled="loading" @click="fetchGroups">
                    <RefreshCw class="w-4 h-4" :class="{ 'animate-spin': loading }" />
                </Button>
                <Button v-if="authStore.isAdmin" @click="sheetOpen = true">
                    <Plus class="w-4 h-4" />
                    New Sync Group
                </Button>
            </div>
        </div>

        <!-- Error banner -->
        <Alert v-if="error" variant="destructive">
            <AlertDescription>{{ error }}</AlertDescription>
        </Alert>

        <!-- Table -->
        <div class="border rounded-md">
            <Table>
                <TableHeader>
                    <TableRow>
                        <TableHead>Name</TableHead>
                        <TableHead>Hub</TableHead>
                        <TableHead>Spokes</TableHead>
                        <TableHead>Status</TableHead>
                        <TableHead>Size</TableHead>
                        <TableHead>Last Synced</TableHead>
                        <TableHead class="w-13" />
                    </TableRow>
                </TableHeader>

                <TableBody>
                    <!-- Loading skeletons -->
                    <template v-if="loading">
                        <TableRow v-for="n in 5" :key="n">
                            <TableCell v-for="col in 7" :key="col">
                                <Skeleton class="w-full h-4" />
                            </TableCell>
                        </TableRow>
                    </template>

                    <!-- Empty state -->
                    <template v-else-if="groups.length === 0">
                        <TableRow>
                            <TableCell colspan="7">
                                <div class="flex flex-col items-center justify-center gap-3 py-16 text-center">
                                    <div class="p-4 rounded-full bg-muted">
                                        <FolderSync class="w-8 h-8 text-muted-foreground" />
                                    </div>
                                    <div>
                                        <p class="font-medium">No sync groups yet</p>
                                        <p class="mt-1 max-w-md text-sm text-muted-foreground">
                                            A sync group keeps one folder the same on several machines. An always-on hub
                                            stores an encrypted copy and passes changes along. Sync is not a backup:
                                            deleting a file on one machine deletes it on all of them.
                                        </p>
                                    </div>
                                    <Button v-if="authStore.isAdmin" size="sm" @click="sheetOpen = true">
                                        <Plus class="w-4 h-4" />
                                        New Sync Group
                                    </Button>
                                </div>
                            </TableCell>
                        </TableRow>
                    </template>

                    <!-- Data rows -->
                    <template v-else>
                        <TableRow v-for="g in groups" :key="g.id"
                            class="cursor-pointer hover:bg-muted/50"
                            tabindex="0"
                            role="link"
                            :aria-label="`View sync group ${g.name}`"
                            @click="router.push(`/sync/${g.id}`)"
                            @keyup.enter="router.push(`/sync/${g.id}`)">
                            <TableCell class="font-medium">{{ g.name }}</TableCell>
                            <TableCell class="text-sm text-muted-foreground">{{ hubName(g) }}</TableCell>
                            <TableCell class="text-sm tabular-nums">{{ spokeCount(g) }}</TableCell>
                            <TableCell>
                                <Badge data-testid="group-status" :variant="groupStatus(g).variant" :class="groupStatus(g).class">
                                    {{ groupStatus(g).label }}
                                </Badge>
                            </TableCell>
                            <TableCell class="text-sm tabular-nums" :class="groupSize(g) > 0 ? '' : 'text-muted-foreground'">
                                {{ groupSize(g) > 0 ? formatBytes(groupSize(g)) : '—' }}
                            </TableCell>
                            <TableCell class="text-sm text-muted-foreground">
                                {{ formatDate(groupLastSynced(g)) }}
                            </TableCell>

                            <!-- Actions dropdown -->
                            <TableCell @click.stop>
                                <!-- Every action changes the group: admins only -->
                                <DropdownMenu v-if="authStore.isAdmin">
                                    <DropdownMenuTrigger as-child>
                                        <Button variant="ghost" size="icon" class="w-8 h-8">
                                            <MoreHorizontal class="w-4 h-4" />
                                            <span class="sr-only">Open actions</span>
                                        </Button>
                                    </DropdownMenuTrigger>
                                    <DropdownMenuContent align="end">
                                        <DropdownMenuItem @click="togglePaused(g)">
                                            <component :is="g.paused ? Play : Pause" class="w-4 h-4 mr-2" />
                                            {{ g.paused ? 'Resume' : 'Pause' }}
                                        </DropdownMenuItem>
                                        <DropdownMenuSeparator />
                                        <DropdownMenuItem class="text-destructive focus:text-destructive"
                                            @click="openDeleteDialog(g)">
                                            <Trash2 class="w-4 h-4 mr-2" />
                                            Delete
                                        </DropdownMenuItem>
                                    </DropdownMenuContent>
                                </DropdownMenu>
                            </TableCell>
                        </TableRow>
                    </template>
                </TableBody>
            </Table>
        </div>

        <!-- Pagination -->
        <div v-if="!loading && totalPages > 1" class="flex items-center justify-between text-sm text-muted-foreground">
            <span>
                Showing {{ offset + 1 }}–{{ Math.min(offset + pageSize, total) }} of {{ total }} sync groups
            </span>
            <div class="flex items-center gap-2">
                <Button variant="outline" size="sm" :disabled="page === 1" @click="goToPage(page - 1)">
                    Previous
                </Button>
                <span class="px-2">{{ page }} / {{ totalPages }}</span>
                <Button variant="outline" size="sm" :disabled="page === totalPages" @click="goToPage(page + 1)">
                    Next
                </Button>
            </div>
        </div>

    </div>

    <!-- Create sheet -->
    <SyncGroupSheet :group="null" :open="sheetOpen" @update:open="sheetOpen = $event" @saved="onCreated" />

    <!-- Delete confirmation dialog -->
    <AlertDialog :open="deleteDialogOpen" @update:open="deleteDialogOpen = $event">
        <AlertDialogContent>
            <AlertDialogHeader>
                <AlertDialogTitle>Delete sync group?</AlertDialogTitle>
                <AlertDialogDescription>
                    <span v-if="groupToDelete">
                        <strong>{{ groupToDelete.name }}</strong> will be deleted and its machines stop syncing.
                        No files are deleted: every machine keeps its copy of the folder as it is now, and the hub
                        keeps its encrypted copy until you remove it yourself.
                    </span>
                </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
                <AlertDialogCancel :disabled="deleteLoading">Cancel</AlertDialogCancel>
                <AlertDialogAction data-testid="confirm-delete-group"
                    class="bg-destructive text-destructive-foreground hover:bg-destructive/90"
                    :disabled="deleteLoading" @click="confirmDelete">
                    {{ deleteLoading ? 'Deleting…' : 'Delete' }}
                </AlertDialogAction>
            </AlertDialogFooter>
        </AlertDialogContent>
    </AlertDialog>
</template>
