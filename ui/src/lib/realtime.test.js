import { describe, expect, it } from 'bun:test'
import {
  eventMatches,
  gapMessage,
  parseSubscriptions,
  realtimeCollections,
  realtimeEvent,
} from './realtime.js'

describe('colecciones en tiempo real', () => {
  it('solo incluye las colecciones marcadas como realtime', () => {
    expect(realtimeCollections([
      { name: 'posts', realtime: true },
      { name: 'notes' },
      { name: 'users', realtime: true },
      null,
    ])).toEqual(['posts', 'users'])
    expect(realtimeCollections()).toEqual([])
  })
})

describe('suscripciones', () => {
  it('separa por comas, recorta y elimina duplicados', () => {
    expect(parseSubscriptions(' posts , notes ,posts, , comments/01J ')).toEqual([
      'posts',
      'notes',
      'comments/01J',
    ])
    expect(parseSubscriptions()).toEqual([])
  })
})

describe('eventos SSE', () => {
  it('normaliza el sobre del outbox y usa el id SSE', () => {
    const event = {
      lastEventId: '42',
      data: JSON.stringify({
        seq: 42,
        collection: 'posts',
        id: '01J',
        action: 'update',
        created_at: 1767225600000,
      }),
    }
    const normalized = realtimeEvent(event)
    expect(normalized.action).toBe('update')
    expect(normalized.collection).toBe('posts')
    expect(normalized.id).toBe('01J')
    expect(normalized.seq).toBe('42')
    expect(normalized.time.toISOString()).toBe('2026-01-01T00:00:00.000Z')
  })

  it('usa la hora actual si el evento no trae created_at', () => {
    const now = new Date('2026-06-01T10:00:00.000Z')
    expect(realtimeEvent({ data: '{"action":"create","collection":"posts"}' }, now).time).toBe(now)
  })

  it('ignora datos que no son JSON válido', () => {
    expect(realtimeEvent({ data: '{' })).toBeNull()
    expect(realtimeEvent({ data: '[]' })).toBeNull()
  })
})

describe('avisos y filtro', () => {
  it('explica el hueco de retención con los identificadores', () => {
    expect(gapMessage({ last_event_id: 10, earliest_available: 20 }))
      .toBe('Se perdió el historial entre #10 y #20. Recarga los datos para ponerte al día.')
    expect(gapMessage({})).toBe('Se perdió parte del historial de eventos.')
  })

  it('filtra por acción, colección o id sin distinguir mayúsculas', () => {
    const event = { action: 'create', collection: 'posts', id: '01JABC' }
    expect(eventMatches(event, 'POSTS')).toBe(true)
    expect(eventMatches(event, '01jabc')).toBe(true)
    expect(eventMatches(event, 'delete')).toBe(false)
    expect(eventMatches(event, '')).toBe(true)
  })
})
