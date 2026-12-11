/**
 * Conversión entre documentos JSON y los controles del formulario del panel.
 *
 * El schema expone `schemaType` además del tipo genérico del panel. Estas
 * funciones usan el tipo real para distinguir, por ejemplo, un timestamp de un
 * número, y mantienen la conversión fuera de los componentes para poder
 * probarla con `bun test`.
 */

function schemaType(field) {
  return String(field?.schemaType || field?.type || '').toLowerCase()
}

/** Tipo de control que corresponde a un campo del schema. */
export function fieldKind(field) {
  const type = schemaType(field)
  if (field?.ref?.table) return 'relation'
  if (type === 'enum' || (Array.isArray(field?.enum) && field.enum.length > 0)) return 'enum'
  if (type === 'timestamp') return 'timestamp'
  if (type === 'json' || type === 'object') return 'json'
  if (type === 'boolean' || type === 'bool') return 'bool'
  if (type === 'integer' || type === 'real' || type === 'number') return 'number'
  if (type === 'array') return 'array'
  if (type === 'blob' || type === 'file') return 'file'
  return 'text'
}

function pad(value) {
  return String(value).padStart(2, '0')
}

/** Convierte un timestamp del API al valor local de `<input type="datetime-local">`. */
export function timestampInputValue(value) {
  if (value === null || value === undefined || value === '') return ''
  const date = value instanceof Date ? value : new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  const milliseconds = date.getMilliseconds()
  return [
    date.getFullYear(),
    '-',
    pad(date.getMonth() + 1),
    '-',
    pad(date.getDate()),
    'T',
    pad(date.getHours()),
    ':',
    pad(date.getMinutes()),
    ':',
    pad(date.getSeconds()),
    milliseconds ? `.${String(milliseconds).padStart(3, '0')}` : '',
  ].join('')
}

/** Convierte el valor de un control timestamp a RFC3339 en UTC. */
export function timestampJSONValue(value) {
  if (value === null || value === undefined || value === '') return { empty: true }
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return { error: 'Fecha y hora inválidas' }
  return { value: date.toISOString() }
}

function isEmpty(value) {
  return value === null || value === undefined || value === ''
}

/** Valor inicial de un control a partir del documento y del default del schema. */
export function formValue(field, raw) {
  let value = raw
  if (value === undefined && field?.default !== undefined) value = field.default
  const kind = fieldKind(field)
  if (value === null || value === undefined) {
    if (kind === 'bool') return false
    return ''
  }
  switch (kind) {
    case 'bool':
      return Boolean(value)
    case 'timestamp':
      return timestampInputValue(value)
    case 'json':
      return typeof value === 'string' ? value : JSON.stringify(value, null, 2)
    case 'array':
      return Array.isArray(value) ? value.join(', ') : String(value)
    case 'number':
    case 'enum':
    case 'file':
      return String(value)
    default:
      return String(value)
  }
}

/** Valores iniciales para crear un documento, respetando los defaults del schema. */
export function defaultFormValues(fields = []) {
  const values = {}
  for (const field of fields) values[field.name] = formValue(field, undefined)
  return values
}

const RELATION_SYSTEM_FIELDS = new Set(['id', 'created', 'updated', 'version', 'passwordHash', 'tokenKey', 'verified'])
const RELATION_LABEL_PRIORITY = ['title', 'name', 'label', 'slug', 'email']

/** Nombre que usa el panel para una tabla referenciada. */
export function relationCollectionName(table) {
  return table === '_dk_users' ? 'users' : String(table || '')
}

/** Campo legible que se usa como etiqueta en un selector de relación. */
export function relationLabelField(fields = []) {
  const candidates = (fields || []).filter((field) => {
    const name = String(field?.name || '')
    if (!name || RELATION_SYSTEM_FIELDS.has(name)) return false
    return !name.toLowerCase().includes('password')
  })
  const text = candidates.filter((field) => ['text', 'uuid', 'enum'].includes(schemaType(field)))
  for (const name of RELATION_LABEL_PRIORITY) {
    if (text.some((field) => field.name === name)) return name
  }
  return text[0]?.name || 'id'
}

/** Etiqueta de una opción de relación, con el ID como último recurso. */
export function relationLabel(record, labelField = 'id') {
  const value = record?.[labelField]
  if (value === null || value === undefined || value === '') return String(record?.id ?? '')
  return String(value)
}

/**
 * Etiqueta legible de un registro expandido (`?expand=`).
 * Busca un escalar string/número no vacío en orden de prioridad, luego en
 * `refField` si se indica y, como último recurso, en `id`.
 */
export function expandedRelationLabel(expanded, refField = '') {
  if (!expanded || typeof expanded !== 'object') return ''
  const scalar = (value) => {
    if (typeof value === 'string') return value.trim() ? String(value) : ''
    if (typeof value === 'number' && Number.isFinite(value)) return String(value)
    return ''
  }
  for (const key of RELATION_LABEL_PRIORITY) {
    const label = scalar(expanded[key])
    if (label) return label
  }
  if (refField) {
    const label = scalar(expanded[refField])
    if (label) return label
  }
  return scalar(expanded.id)
}

function textLength(value) {
  return [...String(value)].length
}

function validateText(field, value) {
  const length = textLength(value)
  if (field.min !== undefined && field.min !== null && length < Number(field.min)) {
    return `Mínimo ${field.min} caracteres`
  }
  if (field.max !== undefined && field.max !== null && length > Number(field.max)) {
    return `Máximo ${field.max} caracteres`
  }
  if (field.pattern) {
    try {
      if (!new RegExp(field.pattern).test(value)) return 'No cumple el patrón del schema'
    } catch {
      // El schema ya valida la expresión; si no compila, no bloqueamos el panel.
    }
  }
  return ''
}

/**
 * Convierte el valor de un control al valor JSON del API.
 * Devuelve `{ empty: true }` para campos opcionales vacíos y `{ error }` si no
 * se puede convertir.
 */
export function parseFormValue(field, value) {
  const kind = fieldKind(field)
  if (kind === 'bool') return { value: Boolean(value) }
  if (isEmpty(value)) return { empty: true }
  switch (kind) {
    case 'timestamp':
      return timestampJSONValue(value)
    case 'number': {
      const number = Number(value)
      if (!Number.isFinite(number)) return { error: 'Número inválido' }
      if (field.min !== undefined && field.min !== null && number < Number(field.min)) {
        return { error: `Mínimo ${field.min}` }
      }
      if (field.max !== undefined && field.max !== null && number > Number(field.max)) {
        return { error: `Máximo ${field.max}` }
      }
      return { value: number }
    }
    case 'enum': {
      if (Array.isArray(field.enum) && field.enum.length && !field.enum.includes(String(value))) {
        return { error: 'Valor no permitido' }
      }
      return { value: String(value) }
    }
    case 'json': {
      try {
        return { value: JSON.parse(String(value)) }
      } catch {
        return { error: 'JSON inválido' }
      }
    }
    case 'array':
      return {
        value: String(value)
          .split(',')
          .map((item) => item.trim())
          .filter(Boolean),
      }
    case 'text': {
      const error = validateText(field, String(value))
      return error ? { error } : { value: String(value) }
    }
    default:
      return { value: String(value) }
  }
}

/**
 * Construye el cuerpo JSON de un documento y los errores por campo.
 * En edición, un campo opcional vacío se envía como `null` para poder borrarlo.
 */
export function buildRecordBody(fields = [], values = {}, { editing = false } = {}) {
  const body = {}
  const errors = {}
  for (const field of fields) {
    const parsed = parseFormValue(field, values[field.name])
    if (parsed.error) {
      errors[field.name] = parsed.error
      continue
    }
    if (parsed.empty) {
      if (field.required && fieldKind(field) !== 'bool') {
        errors[field.name] = 'Campo obligatorio'
      } else if (editing) {
        body[field.name] = null
      }
      continue
    }
    body[field.name] = parsed.value
  }
  return { body, errors, ok: Object.keys(errors).length === 0 }
}
