import { z } from 'zod'

// Validation rules shared by the forms. Each mirrors a rule the server
// enforces — the server stays the authority, so keep the values in sync.

// MIN_PASSWORD_LENGTH mirrors auth.MinPasswordLen on the server.
export const MIN_PASSWORD_LENGTH = 8

// MIN_REPO_PASSWORD_LENGTH mirrors minRepoPasswordLen in the server's policy
// handler: the repository password typed for a policy.
export const MIN_REPO_PASSWORD_LENGTH = 8

// MAX_HOOK_TIMEOUT_SECS mirrors maxHookTimeoutSecs on the server. 0 means
// the agent's default hook timeout.
export const MAX_HOOK_TIMEOUT_SECS = 24 * 60 * 60

// isHttpURL mirrors the server's checks on webhook and healthcheck URLs: an
// absolute http(s) URL with a host.
export function isHttpURL(v: string): boolean {
  try {
    const u = new URL(v)
    return (u.protocol === 'http:' || u.protocol === 'https:') && u.host !== ''
  } catch {
    return false
  }
}

// MAX_RETENTION_KEEP mirrors maxRetentionKeep on the server: the largest
// keep-last/hourly/daily/weekly/monthly/yearly value of a retention.
export const MAX_RETENTION_KEEP = 1000

// passwordSchema is the rule for every new local account password.
export const passwordSchema = z
  .string()
  .min(MIN_PASSWORD_LENGTH, `Password must be at least ${MIN_PASSWORD_LENGTH} characters`)

// integerInRange validates a number input holding a whole number between min
// and max. An empty input is an error rather than 0: on the settings pages 0
// disables a feature, so it must be typed on purpose.
export function integerInRange(min: number, max: number) {
  const message = `Must be a whole number between ${min} and ${max}`
  return z.preprocess(
    (v) => (v === '' || v === null || v === undefined ? undefined : Number(v)),
    z
      .number({ error: (issue) => (issue.input === undefined ? 'A value is required' : message) })
      .int(message)
      .min(min, message)
      .max(max, message),
  )
}

// MAX_SYNC_VERSIONING_DAYS mirrors filesync.MaxVersioningDays: how long a sync
// group may keep replaced and deleted files.
export const MAX_SYNC_VERSIONING_DAYS = 3650

// syncPathSchema mirrors filesync.ValidatePath. The path belongs to another
// machine, so it is absolute when it is a Unix path or a Windows drive path.
export const syncPathSchema = z.string().superRefine((path, ctx) => {
  const issue = (message: string) => ctx.addIssue({ code: 'custom', message })
  if (path === '') return issue('Path is required')
  if (path.trim() !== path) return issue('Path must not start or end with spaces')
  if (path.length > 4096) return issue('Path must not exceed 4096 characters')
  if (!path.startsWith('/') && !/^[A-Za-z]:[\\/]/.test(path)) {
    return issue('Path must be absolute, e.g. /data/files or C:\\Users\\me\\files')
  }
  if (path.split(/[\\/]/).includes('..')) issue('Path must not contain ".."')
})

// parseIgnorePatterns turns the one-per-line textarea of a sync group into its
// patterns, dropping blank lines.
export function parseIgnorePatterns(text: string): string[] {
  return text.split('\n').map((line) => line.trim()).filter((line) => line !== '')
}

// ignorePatternsSchema mirrors filesync.ValidateIgnorePatterns on the textarea
// text. #include would make Syncthing read a file of the agent's host.
export const ignorePatternsSchema = z.string().superRefine((text, ctx) => {
  for (const p of parseIgnorePatterns(text)) {
    if (p.length > 1024) {
      ctx.addIssue({ code: 'custom', message: 'An ignore pattern must not exceed 1024 characters' })
      return
    }
    if (p.startsWith('#include')) {
      ctx.addIssue({ code: 'custom', message: 'Ignore patterns must not use #include' })
      return
    }
  }
})
