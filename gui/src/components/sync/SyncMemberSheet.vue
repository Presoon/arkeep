<script setup lang="ts">
import { ref, watch, computed } from 'vue'
import { useForm, useField } from 'vee-validate'
import { toTypedSchema } from '@vee-validate/zod'
import { z } from 'zod'
import { syncPathSchema } from '@/lib/validation'
import { MODE_LABELS } from '@/lib/syncUtils'
import { api, apiErrorMessage } from '@/services/api'
import type { Agent, ApiResponse, PaginatedResponse, SyncGroup, SyncGroupMember, SyncMemberMode } from '@/types'
import {
    Sheet,
    SheetContent,
    SheetDescription,
    SheetFooter,
    SheetHeader,
    SheetTitle,
} from '@/components/ui/sheet'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
    Field,
    FieldError,
    FieldGroup,
    FieldLabel,
} from '@/components/ui/field'
import {
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { AlertCircle, Loader2 } from '@lucide/vue'

// ---------------------------------------------------------------------------
// Props / emits
// ---------------------------------------------------------------------------

// SyncMemberSheet adds a spoke to a group or edits one. The hub is a member
// too, but it is set when the group is created and has nothing to edit.
const props = defineProps<{
    open: boolean
    group: SyncGroup
    member: SyncGroupMember | null
}>()

const emit = defineEmits<{
    'update:open': [value: boolean]
    saved: [group: SyncGroup]
}>()

const isEdit = computed(() => !!props.member)

const MODES: { value: SyncMemberMode; description: string }[] = [
    { value: 'sendreceive', description: 'Changes made on this machine reach the others, and theirs reach it.' },
    { value: 'sendonly', description: 'Changes made on this machine reach the others; their changes are not applied here.' },
    { value: 'receiveonly', description: 'This machine gets the others\' changes; its own local changes are not sent.' },
]

// ---------------------------------------------------------------------------
// Form
// ---------------------------------------------------------------------------

const schema = toTypedSchema(
    z.object({
        agent_id: z.string().min(1, 'Select an agent.'),
        path: syncPathSchema,
        mode: z.enum(['sendreceive', 'sendonly', 'receiveonly']),
        allow_existing: z.boolean(),
    }),
)

function defaultValues() {
    return { agent_id: '', path: '', mode: 'sendreceive' as SyncMemberMode, allow_existing: false }
}

const { handleSubmit, resetForm, isSubmitting } = useForm({
    validationSchema: schema,
    initialValues: defaultValues(),
})

const { value: agentId, errorMessage: agentError } = useField<string>('agent_id')
const { value: path, errorMessage: pathError } = useField<string>('path')
const { value: mode } = useField<SyncMemberMode>('mode')
const { value: allowExisting } = useField<boolean>('allow_existing')

const submitError = ref<string | null>(null)

// A new path is a new folder: the member syncs it from scratch, and nothing
// is moved out of the old one.
const pathChanged = computed(() => isEdit.value && path.value !== props.member?.path)

// The confirmation given for the old folder says nothing about the new one:
// it has to be given again.
watch(pathChanged, (changed) => {
    if (changed) allowExisting.value = false
})

// ---------------------------------------------------------------------------
// Agents
// ---------------------------------------------------------------------------

const agents = ref<Agent[]>([])
const agentsLoading = ref(false)

// shortcut: only the first 100 agents (the API's page limit) are offered;
// page through them if installs grow past that.
async function fetchAgents() {
    agentsLoading.value = true
    try {
        const res = await api<ApiResponse<PaginatedResponse<Agent>>>('/api/v1/agents?limit=100&offset=0')
        const members = new Set(props.group.members.map((m) => m.agent_id))
        agents.value = res.data.items.filter((a) => a.sync_enabled && !members.has(a.id))
    } catch {
        // Non-fatal — the hint below explains the empty list
        agents.value = []
    } finally {
        agentsLoading.value = false
    }
}

watch(
    () => props.open,
    (open) => {
        if (!open) return
        submitError.value = null
        const m = props.member
        resetForm({
            values: m
                ? { agent_id: m.agent_id, path: m.path, mode: m.mode, allow_existing: m.allow_existing }
                : defaultValues(),
        })
        if (!m) fetchAgents()
    },
    { immediate: true }
)

// ---------------------------------------------------------------------------
// Submit
// ---------------------------------------------------------------------------

const onSubmit = handleSubmit(async (values) => {
    submitError.value = null
    const body = { path: values.path, mode: values.mode, allow_existing: values.allow_existing }
    try {
        const res = props.member
            ? await api<ApiResponse<SyncGroup>>(`/api/v1/sync-groups/${props.group.id}/members/${props.member.id}`, {
                method: 'PATCH',
                body,
            })
            : await api<ApiResponse<SyncGroup>>(`/api/v1/sync-groups/${props.group.id}/members`, {
                method: 'POST',
                body: { agent_id: values.agent_id, ...body },
            })
        emit('update:open', false)
        emit('saved', res.data)
    } catch (e) {
        submitError.value = apiErrorMessage(e, 'Failed to save member')
    }
})

function onOpenChange(value: boolean) {
    if (!value) submitError.value = null
    emit('update:open', value)
}
</script>

<template>
    <Sheet :open="props.open" @update:open="onOpenChange">
        <SheetContent class="sm:max-w-lg overflow-y-auto">
            <SheetHeader>
                <SheetTitle>{{ isEdit ? 'Edit Member' : 'Add Member' }}</SheetTitle>
                <SheetDescription>
                    {{ isEdit ? `Update how ${props.member?.agent_name} syncs this folder.` : `Choose a machine and the folder it keeps in sync with ${props.group.name}.` }}
                </SheetDescription>
            </SheetHeader>

            <form class="py-6 px-4" novalidate @submit="onSubmit">
                <FieldGroup>

                    <Transition enter-active-class="transition-all duration-200"
                        enter-from-class="-translate-y-1 opacity-0" leave-active-class="transition-all duration-150"
                        leave-to-class="-translate-y-1 opacity-0">
                        <Alert v-if="submitError" variant="destructive">
                            <AlertCircle class="size-4" />
                            <AlertDescription>{{ submitError }}</AlertDescription>
                        </Alert>
                    </Transition>

                    <!-- Agent — fixed once added -->
                    <Field>
                        <FieldLabel for="sync-member-agent">Agent</FieldLabel>
                        <Input v-if="isEdit" id="sync-member-agent" :model-value="props.member?.agent_name" disabled />
                        <template v-else>
                            <Select :model-value="agentId" :disabled="agentsLoading || agents.length === 0"
                                @update:model-value="agentId = String($event)">
                                <SelectTrigger id="sync-member-agent"
                                    :class="agentError ? 'border-destructive focus-visible:ring-destructive/30' : ''">
                                    <SelectValue :placeholder="agentsLoading ? 'Loading agents…' : 'Select an agent'" />
                                </SelectTrigger>
                                <SelectContent>
                                    <SelectItem v-for="a in agents" :key="a.id" :value="a.id">
                                        {{ a.name }}
                                    </SelectItem>
                                </SelectContent>
                            </Select>
                            <p v-if="!agentsLoading && agents.length === 0" data-testid="no-sync-agents"
                                class="text-amber-600 dark:text-amber-400 text-xs">
                                No other agent runs file sync. Start an agent with <code>ARKEEP_SYNC_ENABLED=true</code>
                                to add it here.
                            </p>
                            <FieldError v-if="agentError">{{ agentError }}</FieldError>
                        </template>
                    </Field>

                    <Field>
                        <FieldLabel for="sync-member-path">Folder</FieldLabel>
                        <Input id="sync-member-path" v-model="path" placeholder="/home/me/Documents" autocomplete="off"
                            class="font-mono"
                            :class="pathError ? 'border-destructive focus-visible:ring-destructive/30' : ''" />
                        <FieldError v-if="pathError">{{ pathError }}</FieldError>
                        <p class="text-muted-foreground text-xs">
                            Absolute path on that machine, e.g. <code>/home/me/Documents</code> or
                            <code>C:\Users\me\Documents</code>.
                        </p>
                        <p v-if="pathChanged" data-testid="path-change-warning"
                            class="text-amber-600 dark:text-amber-400 text-xs">
                            The machine starts a new initial sync into the new folder. The old folder is left as it
                            is: nothing is moved or deleted.
                        </p>
                    </Field>

                    <Field>
                        <FieldLabel for="sync-member-mode">Mode</FieldLabel>
                        <Select :model-value="mode" @update:model-value="mode = $event as SyncMemberMode">
                            <SelectTrigger id="sync-member-mode">
                                <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                                <SelectItem v-for="m in MODES" :key="m.value" :value="m.value">
                                    {{ MODE_LABELS[m.value] }}
                                </SelectItem>
                            </SelectContent>
                        </Select>
                        <p class="text-muted-foreground text-xs">
                            {{ MODES.find(m => m.value === mode)?.description }}
                        </p>
                    </Field>

                    <div class="flex items-center justify-between gap-3">
                        <div>
                            <p class="text-sm font-medium">This folder already contains files to sync</p>
                            <p class="text-muted-foreground text-xs">
                                Its files are merged into the group. Leave this off and a folder that is not empty
                                waits for your confirmation before anything in it is sent.
                            </p>
                        </div>
                        <Switch :model-value="allowExisting" @update:model-value="allowExisting = $event" />
                    </div>

                    <p v-if="!isEdit" class="text-muted-foreground text-xs">
                        A new member only receives files until its first full sync is done, so a half-filled folder
                        cannot overwrite the others.
                    </p>

                    <SheetFooter class="mt-2 px-0">
                        <Button type="button" variant="outline" :disabled="isSubmitting" @click="onOpenChange(false)">
                            Cancel
                        </Button>
                        <Button type="submit" :disabled="isSubmitting">
                            <Loader2 v-if="isSubmitting" class="size-4 animate-spin" />
                            {{ isSubmitting ? 'Saving…' : (isEdit ? 'Save Changes' : 'Add Member') }}
                        </Button>
                    </SheetFooter>

                </FieldGroup>
            </form>
        </SheetContent>
    </Sheet>
</template>
