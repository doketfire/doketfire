import { describe, expect, it } from 'bun:test'
import {
  buildRecordBody,
  defaultFormValues,
  fieldKind,
  formValue,
  parseFormValue,
  relationCollectionName,
  relationLabel,
  relationLabelField,
  timestampInputValue,
  timestampJSONValue,
} from './record-form.js'

const fields = [
  { name: 'title', schemaType: 'text', type: 'string', required: true, max: 10 },
  { name: 'status', schemaType: 'enum', type: 'string', enum: ['draft', 'published'] },
  { name: 'published_at', schemaType: 'timestamp', type: 'number' },
  { name: 'score', schemaType: 'integer', type: 'number', min: 0, max: 10 },
  { name: 'active', schemaType: 'boolean', type: 'bool' },
  { name: 'meta', schemaType: 'json', type: 'object' },
]

describe('fieldKind', () => {
  it('distingue timestamp y enum del tipo genérico del panel', () => {
    expect(fieldKind({ schemaType: 'timestamp', type: 'number' })).toBe('timestamp')
    expect(fieldKind({ schemaType: 'enum', type: 'string', enum: ['a'] })).toBe('enum')
    expect(fieldKind({ schemaType: 'integer', type: 'number' })).toBe('number')
    expect(fieldKind({ schemaType: 'boolean', type: 'bool' })).toBe('bool')
    expect(fieldKind({ schemaType: 'json', type: 'object' })).toBe('json')
    expect(fieldKind({ type: 'array' })).toBe('array')
    expect(fieldKind({ schemaType: 'uuid', type: 'string', ref: { table: 'users' } })).toBe('relation')
  })
})

describe('relaciones', () => {
  it('elige una etiqueta legible y evita campos internos', () => {
    expect(relationLabelField([
      { name: 'id', schemaType: 'uuid' },
      { name: 'email', schemaType: 'text' },
      { name: 'role', schemaType: 'text' },
      { name: 'verified', schemaType: 'boolean' },
    ])).toBe('email')
    expect(relationLabelField([
      { name: 'id', schemaType: 'uuid' },
      { name: 'body', schemaType: 'text' },
      { name: 'title', schemaType: 'text' },
    ])).toBe('title')
    expect(relationLabelField([{ name: 'id', schemaType: 'uuid' }])).toBe('id')
  })

  it('usa el valor de la etiqueta y cae al ID si falta', () => {
    expect(relationLabel({ id: '01J', email: 'a@example.com' }, 'email')).toBe('a@example.com')
    expect(relationLabel({ id: '01J' }, 'email')).toBe('01J')
  })

  it('traduce la tabla interna de usuarios al nombre del panel', () => {
    expect(relationCollectionName('_dk_users')).toBe('users')
    expect(relationCollectionName('posts')).toBe('posts')
    expect(relationCollectionName(undefined)).toBe('')
  })
})

describe('timestamps', () => {
  it('convierte un timestamp del API al control local y vuelve al mismo instante', () => {
    const iso = '2026-12-03T10:20:30.000Z'
    const input = timestampInputValue(iso)
    expect(input).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}$/)
    expect(timestampJSONValue(input)).toEqual({ value: iso })
  })

  it('conserva los milisegundos al editar', () => {
    const iso = '2026-12-03T10:20:30.123Z'
    expect(timestampJSONValue(timestampInputValue(iso))).toEqual({ value: iso })
  })

  it('rechaza una fecha inválida', () => {
    expect(timestampJSONValue('no-es-fecha')).toEqual({ error: 'Fecha y hora inválidas' })
  })
})

describe('formValue', () => {
  it('usa el default del schema cuando el documento no trae el campo', () => {
    expect(formValue({ name: 'active', schemaType: 'boolean', default: true })).toBe(true)
    expect(formValue({ name: 'title', schemaType: 'text', default: 'Hola' })).toBe('Hola')
  })

  it('serializa objetos y arrays para sus controles', () => {
    expect(formValue({ schemaType: 'json' }, { a: 1 })).toBe('{\n  "a": 1\n}')
    expect(formValue({ type: 'array' }, ['a', 'b'])).toBe('a, b')
  })
})

describe('defaultFormValues', () => {
  it('inicializa todos los campos y respeta defaults', () => {
    expect(defaultFormValues([
      { name: 'title', schemaType: 'text', default: 'Hola' },
      { name: 'active', schemaType: 'boolean', default: true },
      { name: 'score', schemaType: 'integer' },
    ])).toEqual({ title: 'Hola', active: true, score: '' })
  })
})

describe('parseFormValue', () => {
  it('convierte números y valida sus límites', () => {
    expect(parseFormValue({ schemaType: 'integer', min: 0, max: 10 }, '7')).toEqual({ value: 7 })
    expect(parseFormValue({ schemaType: 'integer', min: 0 }, '-1')).toEqual({ error: 'Mínimo 0' })
    expect(parseFormValue({ schemaType: 'integer', max: 10 }, '11')).toEqual({ error: 'Máximo 10' })
    expect(parseFormValue({ schemaType: 'integer' }, 'x')).toEqual({ error: 'Número inválido' })
  })

  it('valida enums, texto, patrones y JSON', () => {
    expect(parseFormValue({ schemaType: 'enum', enum: ['draft', 'published'] }, 'draft'))
      .toEqual({ value: 'draft' })
    expect(parseFormValue({ schemaType: 'enum', enum: ['draft'] }, 'other'))
      .toEqual({ error: 'Valor no permitido' })
    expect(parseFormValue({ schemaType: 'text', min: 3, max: 5 }, 'ab'))
      .toEqual({ error: 'Mínimo 3 caracteres' })
    expect(parseFormValue({ schemaType: 'text', max: 2 }, 'abc'))
      .toEqual({ error: 'Máximo 2 caracteres' })
    expect(parseFormValue({ schemaType: 'text', pattern: '^[a-z]+$' }, 'ABC'))
      .toEqual({ error: 'No cumple el patrón del schema' })
    expect(parseFormValue({ schemaType: 'json' }, '{"a":1}')).toEqual({ value: { a: 1 } })
    expect(parseFormValue({ schemaType: 'json' }, '{')).toEqual({ error: 'JSON inválido' })
  })

  it('separa arrays y marca los campos vacíos', () => {
    expect(parseFormValue({ type: 'array' }, 'uno, dos, ,tres')).toEqual({ value: ['uno', 'dos', 'tres'] })
    expect(parseFormValue({ schemaType: 'text' }, '')).toEqual({ empty: true })
  })
})

describe('buildRecordBody', () => {
  it('construye un documento válido con timestamps y booleanos', () => {
    const result = buildRecordBody(fields, {
      title: 'Hola',
      status: 'draft',
      published_at: '2026-12-03T10:20:30',
      score: '5',
      active: false,
      meta: '{"tags":["go"]}',
    })
    expect(result.ok).toBe(true)
    expect(result.errors).toEqual({})
    expect(result.body.title).toBe('Hola')
    expect(result.body.status).toBe('draft')
    expect(new Date(result.body.published_at).toISOString()).toBe(result.body.published_at)
    expect(result.body.score).toBe(5)
    expect(result.body.active).toBe(false)
    expect(result.body.meta).toEqual({ tags: ['go'] })
  })

  it('marca obligatorios y valores inválidos sin enviar el campo', () => {
    const result = buildRecordBody(fields, {
      title: 'demasiado largo',
      status: 'other',
      score: '99',
      meta: '{',
    })
    expect(result.ok).toBe(false)
    expect(result.errors).toEqual({
      title: 'Máximo 10 caracteres',
      status: 'Valor no permitido',
      score: 'Máximo 10',
      meta: 'JSON inválido',
    })
    expect(result.body).toEqual({ active: false })
  })

  it('omite vacíos al crear y los envía como null al editar', () => {
    const create = buildRecordBody(fields, { title: 'Hola', active: false })
    expect(create.body).toEqual({ title: 'Hola', active: false })

    const edit = buildRecordBody(fields, { title: 'Hola', active: false }, { editing: true })
    expect(edit.body).toEqual({
      title: 'Hola',
      status: null,
      published_at: null,
      score: null,
      active: false,
      meta: null,
    })
  })

  it('exige los campos obligatorios al crear y al editar', () => {
    const result = buildRecordBody(fields, { title: '', active: false }, { editing: true })
    expect(result.errors.title).toBe('Campo obligatorio')
  })
})
