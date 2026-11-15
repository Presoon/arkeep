import { describe, expect, it } from 'vitest'
import {
  ignorePatternsSchema, integerInRange, isHttpURL, MIN_PASSWORD_LENGTH, parseIgnorePatterns, passwordSchema, syncPathSchema,
} from './validation'

// firstMessage returns the first validation error of a failed parse, or
// undefined when the value is valid.
function firstMessage(result: { success: boolean; error?: { issues: { message: string }[] } }) {
  return result.success ? undefined : result.error?.issues[0]?.message
}

describe('passwordSchema', () => {
  it.each([
    ['too short', 'a'.repeat(MIN_PASSWORD_LENGTH - 1), 'Password must be at least 8 characters'],
    ['minimum length', 'a'.repeat(MIN_PASSWORD_LENGTH), undefined],
  ])('%s', (_, value, want) => {
    expect(firstMessage(passwordSchema.safeParse(value))).toBe(want)
  })
})

describe('integerInRange', () => {
  const schema = integerInRange(0, 720)
  const outOfRange = 'Must be a whole number between 0 and 720'

  it.each([
    ['empty input is required', '', 'A value is required'],
    ['undefined is required', undefined, 'A value is required'],
    ['zero is accepted', '0', undefined],
    ['number from a number input', 24, undefined],
    ['upper bound', '720', undefined],
    ['above the range', '721', outOfRange],
    ['below the range', '-1', outOfRange],
    ['decimal', '1.5', outOfRange],
    ['not a number', 'abc', outOfRange],
  ])('%s', (_, value, want) => {
    expect(firstMessage(schema.safeParse(value))).toBe(want)
  })

  it('returns the value as a number', () => {
    expect(schema.parse('24')).toBe(24)
  })
})

describe('isHttpURL', () => {
  it.each([
    ['https://hooks.example.com/arkeep', true],
    ['http://10.0.0.1:8080/hook', true],
    ['ftp://example.com', false],
    ['hooks.example.com', false],
    ['', false],
  ])('%s', (value, want) => {
    expect(isHttpURL(value)).toBe(want)
  })
})

describe('syncPathSchema', () => {
  const notAbsolute = 'Path must be absolute, e.g. /data/files or C:\\Users\\me\\files'

  it.each([
    ['unix path', '/data/files', undefined],
    ['windows path', 'C:\\Users\\me\\files', undefined],
    ['windows path with slashes', 'd:/files', undefined],
    ['empty', '', 'Path is required'],
    ['padded', ' /data', 'Path must not start or end with spaces'],
    ['relative', 'data/files', notAbsolute],
    ['drive without separator', 'C:files', notAbsolute],
    ['parent segment', '/data/../etc', 'Path must not contain ".."'],
    ['parent segment on windows', 'C:\\data\\..\\x', 'Path must not contain ".."'],
    ['dots inside a name', '/data/..hidden', undefined],
  ])('%s', (_, value, want) => {
    expect(firstMessage(syncPathSchema.safeParse(value))).toBe(want)
  })
})

describe('ignore patterns', () => {
  it('reads one pattern per line and drops blank lines', () => {
    expect(parseIgnorePatterns('*.tmp\r\n\n  node_modules  \n')).toEqual(['*.tmp', 'node_modules'])
  })

  it.each([
    ['none', '', undefined],
    ['plain patterns', '*.tmp\n(?d).DS_Store', undefined],
    ['include', '*.tmp\n#include .stignore-extra', 'Ignore patterns must not use #include'],
    ['too long', 'a'.repeat(1025), 'An ignore pattern must not exceed 1024 characters'],
  ])('%s', (_, value, want) => {
    expect(firstMessage(ignorePatternsSchema.safeParse(value))).toBe(want)
  })
})
