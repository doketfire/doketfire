/**
 * Utilidades del panel de tiempo real.
 *
 * El backend publica eventos SSE de tipo `change` con el sobre del outbox y
 * envía el identificador de cliente en un evento `connect`. Estas funciones
 * aíslan el formato del protocolo para poder probarlo sin navegador.
 */

import { parseJson } from './format.js'

/** Nombres de las colecciones que publican cambios en tiempo real. */
export function realtimeCollections(collections = []) {
  return (collections || [])
    .filter((collection) => collection?.realtime && collection?.name)
    .map((collection) => collection.name)
}

/** Lista de suscripciones separadas por comas, sin duplicados ni vacíos. */
export function parseSubscriptions(text = '') {
  return [...new Set(
    String(text || '')
      .split(',')
      .map((item) => item.trim())
      .filter(Boolean)
  )]
}

/** Normaliza un evento SSE `change`; devuelve null si el JSON no es válido. */
export function realtimeEvent(event, now = new Date()) {
  const parsed = parseJson(event?.data)
  if (!parsed.ok || !parsed.value || typeof parsed.value !== 'object' || Array.isArray(parsed.value)) {
    return null
  }
  const payload = parsed.value
  const seq = event?.lastEventId || (payload.seq === undefined ? '' : String(payload.seq))
  const created = payload.created_at ? new Date(payload.created_at) : now
  return {
    action: payload.action || 'evento',
    collection: payload.collection || '—',
    id: payload.id || '',
    seq,
    time: Number.isNaN(created.getTime()) ? now : created,
  }
}

/** Texto del aviso cuando el outbox ya no conserva todo el historial. */
export function gapMessage(payload) {
  const last = payload?.last_event_id
  const earliest = payload?.earliest_available
  if (last === undefined || earliest === undefined) {
    return 'Se perdió parte del historial de eventos.'
  }
  return `Se perdió el historial entre #${last} y #${earliest}. Recarga los datos para ponerte al día.`
}

/** Comprueba si un evento coincide con el filtro de texto del panel. */
export function eventMatches(event, filter = '') {
  const needle = String(filter || '').trim().toLowerCase()
  if (!needle) return true
  return `${event?.action || ''} ${event?.collection || ''} ${event?.id || ''}`
    .toLowerCase()
    .includes(needle)
}
