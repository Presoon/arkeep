<script setup lang="ts">
import { ref, watch, computed } from 'vue'
import { useForm, useField } from 'vee-validate'
import { toTypedSchema } from '@vee-validate/zod'
import { z } from 'zod'
import { ignorePatternsSchema, integerInRange, MAX_SYNC_VERSIONING_DAYS, parseIgnorePatterns } from '@/lib/validation'
import { api, apiErrorMessage } from '@/services/api'
import type { Agent, ApiResponse, PaginatedResponse, SyncGroup } from '@/types'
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
import { AlertCircle, Loader2 } from '@lucide/vue'

// ---------------------------------------------------------------------------
// Props / emits
// ---------------------------------------------------------------------------

const props = defineProps<{
    open: boolean
    group: SyncGroup | null
}>()

const emit = defineEmits<{
    'update:open': [value: boolean]
    saved: [group: SyncGroup]
}>()

const isEdit = computed(() => !!props.group)

// ---------------------------------------------------------------------------
// Form
// ---------------------------------------------------------------------------

const schema = toTypedSchema(
    z.object({
        name: z.string().trim().min(1, 'Name is required').max(100, 'Name must not exceed 100 characters'),
        hub_agent_id: z.string(),
        ignore_patterns: ignorePatternsSchema,
        versioning_days: integerInRange(0, MAX_SYNC_VERSIONING_DAYS),
    }).superRefine((v, ctx) => {
        // The hub is chosen once, on create.
        if (!isEdit.value && !v.hub_agent_id) {
            ctx.addIssue({ code: 'custom', path: ['hub_agent_id'], message: 'Select a hub agent.' })
        }
    }),
)

function defaultValues() {
    return { name: '', hub_agent_id: '', ignore_patterns: '', versioning_days: 30 as number | string }
}

const { handleSubmit, resetForm, isSubmitting } = useForm({
    validationSchema: schema,
    initialValues: defaultValues(),
})

const { value: name, errorMessage: nameError } = useField<string>('name')
const { value: hubAgentId, errorMessage: hubAgentError } = useField<string>('hub_agent_id')
const { value: ignorePatterns, errorMessage: ignorePatternsError } = useField<string>('ignore_patterns')
const { value: versioningDays, errorMessage: versioningDaysError } = useField<number | string>('versioning_days')

const submitError = ref<string | null>(null)

// ---------------------------------------------------------------------------
// Hub agents
// ---------------------------------------------------------------------------

const hubAgents = ref<Agent[]>([])
const agentsLoading = ref(false)

// shortcut: only the first 100 agents (the API's page limit) are offered;
// page through them if installs grow past that.
async function fetchHubAgents() {
    agentsLoading.value = true
    try {
        const res = await api<ApiResponse<PaginatedResponse<Agent>>>('/api/v1/agents?limit=100&offset=0')
        hubAgents.value = res.data.items.filter((a) => a.sync_hub)
    } catch {
        // Non-fatal — the hint below explains the empty list
        hubAgents.value = []
    } finally {
        agentsLoading.value = false
    }
}

// Prefill or reset when the sheet opens.
watch(
    () => props.open,
    (open) => {
        if (!open) return
        submitError.value = null
        const g = props.group
        resetForm({
            values: g
                ? { name: g.name, hub_agent_id: '', ignore_patterns: g.ignore_patterns.join('\n'), versioning_days: g.versioning_days }
                : defaultValues(),
        })
        if (!g) fetchHubAgents()
    },
    { immediate: true }
)

const hubName = computed(() => props.group?.members.find((m) => m.role === 'hub')?.agent_name ?? '—')

// ---------------------------------------------------------------------------
// Submit
// ---------------------------------------------------------------------------

const onSubmit = handleSubmit(async (values) => {
    submitError.value = null
    const settings = {
        name: values.name.trim(),
        ignore_patterns: parseIgnorePatterns(values.ignore_patterns),
        versioning_days: Number(values.versioning_days),
    }
    try {
        const res = props.group
            ? await api<ApiResponse<SyncGroup>>(`/api/v1/sync-groups/${props.group.id}`, { method: 'PATCH', body: settings })
            : await api<ApiResponse<SyncGroup>>('/api/v1/sync-groups', {
                method: 'POST',
                body: { ...settings, hub_agent_id: values.hub_agent_id },
            })
        emit('update:open', false)
        emit('saved', res.data)
    } catch (e) {
        submitError.value = apiErrorMessage(e, 'Failed to save sync group')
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
                <SheetTitle>{{ isEdit ? 'Edit Sync Group' : 'New Sync Group' }}</SheetTitle>
                <SheetDescription>
                    {{ isEdit ? 'Update the sync group settings.' : 'Choose the hub that holds the group\'s encrypted copy. You add the machines to sync next.' }}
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

                    <Field>
                        <FieldLabel for="sync-group-name">Name</FieldLabel>
                        <Input id="sync-group-name" v-model="name" placeholder="e.g. Documents" autocomplete="off"
                            :class="nameError ? 'border-destructive focus-visible:ring-destructive/30' : ''" />
                        <FieldError v-if="nameError">{{ nameError }}</FieldError>
                    </Field>

                    <!-- Hub — chosen on create only -->
                    <Field>
                        <FieldLabel for="sync-group-hub">Hub</FieldLabel>
                        <template v-if="isEdit">
                            <Input id="sync-group-hub" :model-value="hubName" disabled />
                            <p class="text-muted-foreground text-xs">The hub cannot be changed after creation.</p>
                        </template>
                        <template v-else>
                            <Select :model-value="hubAgentId" :disabled="agentsLoading || hubAgents.length === 0"
                                @update:model-value="hubAgentId = String($event)">
                                <SelectTrigger id="sync-group-hub"
                                    :class="hubAgentError ? 'border-destructive focus-visible:ring-destructive/30' : ''">
                                    <SelectValue :placeholder="agentsLoading ? 'Loading agents…' : 'Select a hub agent'" />
                                </SelectTrigger>
                                <SelectContent>
                                    <SelectItem v-for="a in hubAgents" :key="a.id" :value="a.id">
                                        {{ a.name }}
                                    </SelectItem>
                                </SelectContent>
                            </Select>
                            <p v-if="!agentsLoading && hubAgents.length === 0" data-testid="no-hub-agents"
                                class="text-amber-600 dark:text-amber-400 text-xs">
                                No agent can be a hub yet. Start an always-on agent with
                                <code>ARKEEP_SYNC_ENABLED=true</code> and <code>ARKEEP_SYNC_HUB_ADDR</code> set to the
                                address the other machines reach it at.
                            </p>
                            <p v-else class="text-muted-foreground text-xs">
                                The hub stores an encrypted copy of the folder and relays changes between the other
                                machines. It is the only machine they connect to.
                            </p>
                            <FieldError v-if="hubAgentError">{{ hubAgentError }}</FieldError>
                        </template>
                    </Field>

                    <Field>
                        <FieldLabel for="sync-group-ignore">
                            Ignore Patterns <span class="text-muted-foreground font-normal">(optional)</span>
                        </FieldLabel>
                        <textarea id="sync-group-ignore" v-model="ignorePatterns" rows="4"
                            placeholder="*.tmp&#10;(?d).DS_Store&#10;node_modules"
                            class="border-input bg-background placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-ring/50 flex w-full rounded-md border px-3 py-2 text-sm shadow-xs transition-[color,box-shadow] focus-visible:ring-[3px] resize-none font-mono"
                            :class="ignorePatternsError ? 'border-destructive focus-visible:ring-destructive/30' : ''" />
                        <FieldError v-if="ignorePatternsError">{{ ignorePatternsError }}</FieldError>
                        <p class="text-muted-foreground text-xs">
                            One Syncthing ignore pattern per line. Matching files are not synced.
                        </p>
                    </Field>

                    <Field>
                        <FieldLabel for="sync-group-versioning">Keep replaced and deleted files for (days)</FieldLabel>
                        <Input id="sync-group-versioning" v-model="versioningDays" type="number" min="0"
                            :max="MAX_SYNC_VERSIONING_DAYS"
                            :class="versioningDaysError ? 'border-destructive focus-visible:ring-destructive/30' : ''" />
                        <FieldError v-if="versioningDaysError">{{ versioningDaysError }}</FieldError>
                        <p class="text-muted-foreground text-xs">
                            Sync is not a backup: a file deleted on one machine is deleted on all of them. Each
                            machine keeps the previous copy for this many days. 0 keeps nothing.
                        </p>
                    </Field>

                    <SheetFooter class="mt-2 px-0">
                        <Button type="button" variant="outline" :disabled="isSubmitting" @click="onOpenChange(false)">
                            Cancel
                        </Button>
                        <Button type="submit" :disabled="isSubmitting">
                            <Loader2 v-if="isSubmitting" class="size-4 animate-spin" />
                            {{ isSubmitting ? 'Saving…' : (isEdit ? 'Save Changes' : 'Create Sync Group') }}
                        </Button>
                    </SheetFooter>

                </FieldGroup>
            </form>
        </SheetContent>
    </Sheet>
</template>
