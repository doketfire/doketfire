<script>
  import { onMount, tick } from 'svelte'
  import { api } from '../lib/api.js'
  import { SYSTEM_FIELDS } from '../lib/api-reference.js'
  import { formatDate, formatNumber, truncate } from '../lib/format.js'
  import {
    buildRecordBody,
    defaultFormValues,
    expandedRelationLabel,
    fieldKind,
    formValue,
    relationCollectionName,
    relationLabel,
    relationLabelField,
  } from '../lib/record-form.js'
  import { notify, openCollection } from '../lib/stores.js'
  import ApiReference from '../lib/components/ApiReference.svelte'
  import Icon from '../lib/components/Icon.svelte'
  import Modal from '../lib/components/Modal.svelte'
  import ConfirmDialog from '../lib/components/ConfirmDialog.svelte'
  import StateBlock from '../lib/components/StateBlock.svelte'

  const ruleOps = [
    ['list', 'Ver lista'],
    ['view', 'Ver detalle'],
    ['create', 'Crear'],
    ['update', 'Editar'],
    ['delete', 'Eliminar'],
  ]

  let collections = $state([])
  let collectionFilter = $state('')
  let selected = $state('')
  let detail = $state(null)
  let loading = $state(false)
  let listError = $state('')
  let tab = $state('records')

  let records = $state([])
  let recordsLoading = $state(false)
  let recordsError = $state('')
  let query = $state({ filter: '', sort: '', limit: 25 })
  let cursor = $state('')
  let nextCursor = $state('')
  let cursorStack = $state([])

  let recordOpen = $state(false)
  let recordMode = $state('create')
  let recordId = $state('')
  let recordJson = $state('{}')
  let savingRecord = $state(false)
  let recordValues = $state({})
  let recordErrors = $state({})
  let relationOptions = $state({})
  let relationErrors = $state({})
  let relationLoading = $state(false)

  let deleteRecordTarget = $state(null)
  let deleteRecordOpen = $state(false)

  let fieldDraft = $state([])
  let accessDraft = $state({})
  let indexDraft = $state([])
  let cascadeDraft = $state([])
  let newFieldName = $state('')
  let newFieldType = $state('text')
  let newFieldRequired = $state(false)
  let newFieldDefault = $state('')
  let newFieldEnum = $state('')
  let savingField = $state(false)
  let schemaSaved = $state(false)

  let pendingOpen = ''

  $effect(() => {
    if (schemaSaved && selected) {
      void loadSelected({ resetTab: false })
    }
  })

  const formFields = $derived(
    (detail?.fields || [])
      .filter((f) => !SYSTEM_FIELDS.has(f.name))
      .map((f) => ({ ...f, label: fieldLabel(f.name), kind: fieldKind(f) }))
  )

  const visibleFields = $derived(
    (detail?.fields || []).filter((f) => !SYSTEM_FIELDS.has(f.name))
  )

  const filteredCollections = $derived.by(() => {
    const term = collectionFilter.trim().toLowerCase()
    if (!term) return collections
    return collections.filter((col) => col.name.toLowerCase().includes(term))
  })

  function fieldLabel(name) {
    return String(name || '')
      .replace(/([a-z0-9])([A-Z])/g, '$1 $2')
      .replace(/[_-]+/g, ' ')
      .replace(/^\w/, (c) => c.toUpperCase())
  }

  function displayValue(value) {
    if (value === null || value === undefined) return '—'
    if (typeof value === 'object') return truncate(JSON.stringify(value), 40)
    return truncate(String(value), 40)
  }

  function recordCellValue(record, field) {
    if (fieldKind(field) === 'relation') {
      const label = expandedRelationLabel(record.expand?.[field.name], field.ref?.field || '')
      if (label) return displayValue(label)
    }
    return displayValue(record[field.name])
  }

  function resetPagination() {
    cursor = ''
    nextCursor = ''
    cursorStack = []
  }

  function selectCollection(name) {
    selected = name
    resetPagination()
    return loadSelected()
  }

  async function loadCollections() {
    listError = ''
    try {
      const data = await api('/api/admin/collections', { key: 'collections-list' })
      collections = data?.items || []
      const current = collections.find((c) => c.name === selected)
      if (current && detail) detail = { ...detail, documentCount: current.documentCount }
      if (pendingOpen && collections.some((c) => c.name === pendingOpen)) {
        const name = pendingOpen
        pendingOpen = ''
        await selectCollection(name)
      } else if (!selected && collections.length) {
        await selectCollection(collections[0].name)
      } else if (selected && !collections.some((c) => c.name === selected)) {
        const name = collections[0]?.name || ''
        detail = null
        if (name) await selectCollection(name)
        else selected = ''
      }
    } catch (error) {
      listError = error instanceof Error ? error.message : String(error)
    }
  }

  async function loadSelected({ resetTab = true } = {}) {
    if (!selected) return
    loading = true
    try {
      detail = await api(`/api/admin/collections/${encodeURIComponent(selected)}`, {
        key: `col-detail-${selected}`,
      })
      if (resetTab) tab = 'records'
      resetDrafts()
      await loadRecords()
    } catch (error) {
      recordsError = error instanceof Error ? error.message : String(error)
      detail = null
    } finally {
      loading = false
    }
  }

  function resetDrafts() {
    newFieldName = ''
    newFieldType = 'text'
    newFieldRequired = false
    newFieldDefault = ''
    newFieldEnum = ''
    schemaSaved = false
    fieldDraft = (detail?.fields || []).filter((f) => !SYSTEM_FIELDS.has(f.name)).map((f) => ({ ...f }))
    indexDraft = (detail?.indexes || []).map((i) => ({ ...i }))
    cascadeDraft = (detail?.cascade || []).map((c) => ({ ...c }))
    const access = {}
    for (const [op] of ruleOps) {
      const present = Object.prototype.hasOwnProperty.call(detail?.rules || {}, op)
      const expr = present ? String(detail.rules[op] || '') : ''
      if (!present) access[op] = { mode: 'blocked', expr: '' }
      else if (expr === '') access[op] = { mode: 'public', expr: '' }
      else if (expr === 'request.auth != null') access[op] = { mode: 'auth', expr: '' }
      else access[op] = { mode: 'custom', expr }
    }
    accessDraft = access
  }

  async function addField() {
    const name = newFieldName.trim()
    if (!name) {
      notify('Escribe un nombre para el campo.', 'error')
      return
    }
    const field = { name, type: newFieldType, required: newFieldRequired }
    if (newFieldType === 'enum') {
      field.enum = newFieldEnum.split(',').map((value) => value.trim()).filter(Boolean)
      if (!field.enum.length) {
        notify('Añade al menos una opción para el campo enum.', 'error')
        return
      }
    }
    if (newFieldDefault !== '') {
      try {
        if (['integer', 'timestamp'].includes(newFieldType)) {
          field.default = Number(newFieldDefault)
          if (!Number.isSafeInteger(field.default)) throw new Error()
        } else if (newFieldType === 'real') {
          field.default = Number(newFieldDefault)
          if (!Number.isFinite(field.default)) throw new Error()
        } else if (newFieldType === 'boolean') {
          if (!['true', 'false'].includes(newFieldDefault)) throw new Error()
          field.default = newFieldDefault === 'true'
        } else {
          field.default = newFieldDefault
        }
      } catch {
        notify('El valor predeterminado no coincide con el tipo del campo.', 'error')
        return
      }
    }
    savingField = true
    try {
      await api(`/api/admin/collections/${encodeURIComponent(selected)}`, {
        method: 'PATCH',
        body: { fields: [field] },
      })
      schemaSaved = true
      newFieldName = ''
      newFieldRequired = false
      newFieldDefault = ''
      newFieldEnum = ''
      notify('Campo guardado y aplicado inmediatamente.', 'success')
    } catch (error) {
      notify(error instanceof Error ? error.message : String(error), 'error')
    } finally {
      savingField = false
    }
  }

  function expandableRelationFields() {
    if (!detail || detail.type === 'auth') return []
    return visibleFields
      .filter((field) => fieldKind(field) === 'relation')
      .slice(0, 10)
      .map((field) => field.name)
  }

  async function loadExpandedRelations(collection, params) {
    try {
      const data = await api(`/api/collections/${encodeURIComponent(collection)}/records`, {
        key: `records-expand-${collection}`,
        params,
      })
      if (collection !== selected) return
      const expandById = new Map()
      for (const row of data?.records || []) {
        if (row && typeof row === 'object' && row.expand && typeof row.expand === 'object') {
          expandById.set(row.id, row.expand)
        }
      }
      if (!expandById.size) return
      records = records.map((record) =>
        expandById.has(record.id) ? { ...record, expand: expandById.get(record.id) } : record
      )
    } catch {
      // Silencioso a propósito: la tabla ya muestra los IDs sin expandir.
    }
  }

  async function loadRecords() {
    if (!selected) return
    const collection = selected
    recordsLoading = true
    recordsError = ''
    let expandRequest = null
    try {
      const params = {}
      if (query.filter) params.filter = query.filter
      if (query.sort) params.sort = query.sort
      if (cursor) params.cursor = cursor
      params.limit = query.limit || 25
      const expandFields = expandableRelationFields()
      if (expandFields.length) {
        expandRequest = { collection, params: { ...params, expand: expandFields.join(',') } }
      }
      const data = await api(`/api/admin/collections/${encodeURIComponent(collection)}/records`, {
        key: `records-${collection}`,
        params,
      })
      records = data?.items || []
      nextCursor = data?.nextCursor || ''
    } catch (error) {
      recordsError = error instanceof Error ? error.message : String(error)
      expandRequest = null
    } finally {
      recordsLoading = false
    }
    if (expandRequest) void loadExpandedRelations(expandRequest.collection, expandRequest.params)
  }

  function searchRecords() {
    resetPagination()
    loadRecords()
  }

  function clearRecordQuery() {
    query.filter = ''
    query.sort = ''
    searchRecords()
  }

  // Orden al hacer clic en una cabecera: ascendente → descendente → sin orden.
  function sortBy(key) {
    if (query.sort === key) query.sort = `-${key}`
    else if (query.sort === `-${key}`) query.sort = ''
    else query.sort = key
    searchRecords()
  }

  function sortState(key) {
    if (query.sort === key) return 'ascending'
    if (query.sort === `-${key}`) return 'descending'
    return undefined
  }

  async function openRecord(record = null) {
    recordMode = record ? 'edit' : 'create'
    recordId = record?.id || ''
    const recordData = { ...(record || {}) }
    delete recordData.expand
    recordJson = JSON.stringify(recordData, null, 2)
    syncFormFromJson(recordData, { defaults: !record })
    if (!record && detail?.type === 'auth') {
      recordValues = { ...recordValues, role: recordValues.role || 'user', password: '' }
    }
    recordOpen = true
    await loadRelationOptions()
    await tick()
    // El <dialog> tarda un instante en abrirse; enfoca el primer campo al final.
    setTimeout(() => {
      const first = document.querySelector(
        '#record-form input:not([type="hidden"]):not([disabled]), #record-form select:not([disabled]), #record-form textarea:not([disabled])'
      )
      first?.focus({ preventScroll: true })
    }, 80)
  }

  async function loadRelationOptions() {
    const fields = formFields.filter((field) => field.kind === 'relation' && field.ref?.table)
    relationErrors = {}
    if (!fields.length) {
      relationOptions = {}
      return
    }
    relationLoading = true
    try {
      const tables = [...new Set(fields.map((field) => relationCollectionName(field.ref.table)))]
      const entries = await Promise.all(
        tables.map(async (table) => {
          const target = await api(`/api/admin/collections/${encodeURIComponent(table)}`, {
            key: `relation-detail-${table}`,
          })
          const page = await api(`/api/admin/collections/${encodeURIComponent(table)}/records`, {
            params: { limit: 200 },
          })
          return [table, { labelField: relationLabelField(target?.fields), items: page?.items || [] }]
        })
      )
      relationOptions = Object.fromEntries(entries)
    } catch (error) {
      relationOptions = {}
      relationErrors = { all: error instanceof Error ? error.message : String(error) }
    } finally {
      relationLoading = false
    }
  }

  function relationItems(field) {
    const entry = relationOptions[relationCollectionName(field.ref?.table)]
    const key = field.ref?.field || 'id'
    const items = entry?.items || []
    const current = recordValues[field.name]
    if (current && !items.some((item) => String(item[key]) === String(current))) {
      return [{ id: current, [key]: current }, ...items]
    }
    return items
  }

  function syncFormFromJson(source, { defaults = false } = {}) {
    if (defaults) {
      recordValues = defaultFormValues(formFields)
    } else {
      const values = {}
      for (const field of formFields) {
        values[field.name] = formValue(field, source[field.name] ?? null)
      }
      recordValues = values
    }
    recordErrors = {}
  }

  function syncJsonFromForm() {
    const result = buildRecordBody(formFields, recordValues, { editing: recordMode === 'edit' })
    recordErrors = result.errors
    if (!result.ok) return false
    recordJson = JSON.stringify(result.body, null, 2)
    return true
  }

  async function saveRecord() {
    if (formFields.length && !syncJsonFromForm()) {
      notify('Revisa los campos marcados.', 'error')
      return
    }
    let body
    try {
      body = formFields.length ? JSON.parse(recordJson) : JSON.parse(recordJson || '{}')
    } catch {
      notify('El contenido JSON no es válido.', 'error')
      return
    }
    if (!body || typeof body !== 'object' || Array.isArray(body)) {
      notify('El documento debe ser un objeto JSON.', 'error')
      return
    }
    if (recordMode === 'create' && detail?.type === 'auth') {
      const password = String(recordValues.password || '')
      if (password.length < 8) {
        notify('La contraseña debe tener al menos 8 caracteres.', 'error')
        return
      }
      body.password = password
    }
    for (const key of ['id', 'created', 'updated', 'passwordHash', 'tokenKey', 'expand']) delete body[key]
    savingRecord = true
    try {
      const path = `/api/admin/collections/${encodeURIComponent(selected)}/records`
      if (recordMode === 'create') {
        await api(path, { method: 'POST', body })
      } else {
        await api(`${path}/${encodeURIComponent(recordId)}`, { method: 'PATCH', body })
      }
      recordOpen = false
      if (recordMode === 'create') {
        resetPagination()
      }
      await loadRecords()
      await loadCollections()
      notify(recordMode === 'create' ? 'Documento creado' : 'Documento actualizado', 'success')
    } catch (error) {
      notify(error instanceof Error ? error.message : String(error), 'error')
    } finally {
      savingRecord = false
    }
  }

  async function deleteRecord() {
    const id = deleteRecordTarget?.id
    if (!id) return
    await api(`/api/admin/collections/${encodeURIComponent(selected)}/records/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    })
    deleteRecordTarget = null
    deleteRecordOpen = false
    await loadRecords()
    await loadCollections()
    notify('Documento eliminado', 'success')
  }

  function nextPage() {
    if (!nextCursor) return
    cursorStack = [...cursorStack, cursor]
    cursor = nextCursor
    loadRecords()
  }

  function prevPage() {
    if (!cursorStack.length) return
    const stack = cursorStack.slice(0, -1)
    cursor = cursorStack[cursorStack.length - 1] || ''
    cursorStack = stack
    loadRecords()
  }

  onMount(() => {
    const unsubscribeOpen = openCollection.subscribe((name) => {
      if (!name) return
      pendingOpen = name
      openCollection.set('')
      if (collections.length) {
        pendingOpen = ''
        selectCollection(name)
      }
    })
    loadCollections()
    return () => {
      unsubscribeOpen()
    }
  })
</script>

<div class="stack">
  <div class="page-head">
    <div class="page-title">
      <h1>Colecciones</h1>
      <p class="page-subtitle">Consulta el esquema y gestiona los documentos definidos en tu configuración.</p>
    </div>
  </div>

  {#if listError}
    <div class="callout callout-danger">
      <span>{listError}</span>
      <span class="spacer"></span>
      <button type="button" class="btn btn-sm" onclick={() => loadCollections()}>Reintentar</button>
    </div>
  {/if}

  <div class="callout callout-info">
    <span aria-hidden="true">ℹ</span>
    <span>
      El esquema se conserva en <code>doketfire.yaml</code>. Puedes añadir campos desde la pestaña
      Campos; los cambios se guardan en YAML y se aplican inmediatamente. Para eliminar, renombrar
      o cambiar campos existentes, edita el archivo manualmente.
    </span>
  </div>

  <div class="split">
    <aside class="card side-panel">
      <div class="row mb-2">
        <h2>Colecciones</h2>
        <span class="spacer"></span>
        <span class="badge">{collections.length}</span>
      </div>
      {#if collections.length > 6}
        <div class="search-input mb-2">
          <Icon name="search" size={14} />
          <input
            class="input"
            type="search"
            placeholder="Filtrar colecciones"
            bind:value={collectionFilter}
            aria-label="Filtrar colecciones"
          />
        </div>
      {/if}
      <div class="stack list-stack">
        {#each filteredCollections as col (col.name)}
          <button
            type="button"
            class="btn btn-ghost btn-block collection-btn"
            class:btn-subtle={selected === col.name}
            aria-current={selected === col.name || undefined}
            onclick={() => selectCollection(col.name)}
          >
            <Icon name={col.type === 'auth' ? 'users' : 'database'} size={14} />
            <span class="truncate">{col.name}</span>
            <span class="spacer"></span>
            <span class="badge">{col.documentCount}</span>
          </button>
        {:else}
          {#if collectionFilter.trim()}
            <p class="muted tiny center">Sin coincidencias para «{collectionFilter.trim()}».</p>
            <div class="center">
              <button type="button" class="btn btn-xs btn-ghost" onclick={() => (collectionFilter = '')}>Limpiar filtro</button>
            </div>
          {:else}
            <p class="muted tiny center">No hay colecciones todavía.</p>
          {/if}
        {/each}
      </div>
    </aside>

    <section class="card detail-panel">
      {#if loading && !detail}
        <StateBlock kind="loading" title="Cargando colección…" />
      {:else if !detail}
        <div class="welcome center">
          <div class="welcome-icon" aria-hidden="true"><Icon name="database" size={28} /></div>
          <h2>{collections.length ? 'Selecciona una colección' : 'Añade tu primera colección'}</h2>
          <p class="muted">
            {collections.length
              ? 'Elige una de la lista para ver sus documentos.'
              : 'Define una tabla en doketfire.yaml y reinicia el servidor. El panel la mostrará automáticamente.'}
          </p>
          {#if !collections.length}
            <pre class="schema-snippet">tables:
  articulos:
    fields:
      titulo: &#123; type: text, required: true &#125;
      publicado: &#123; type: boolean, default: false &#125;</pre>
          {/if}
        </div>
      {:else}
        <div class="page-head">
          <div class="page-title">
            <h2>{detail.name}</h2>
            <div class="badge-row">
              <span class="badge badge-info">{detail.type === 'auth' ? 'Usuarios' : 'Datos'}</span>
              {#if detail.realtime}<span class="badge badge-ok">Tiempo real</span>{/if}
              <span class="badge">{formatNumber(detail.documentCount)} documentos</span>
            </div>
          </div>
          <div class="page-actions">
            <button type="button" class="btn btn-sm btn-success-outline" onclick={() => openRecord()}>
              <Icon name="plus" size={13} /> {detail.type === 'auth' ? 'Nuevo usuario' : 'Nuevo documento'}
            </button>
          </div>
        </div>

        <div class="tabs" role="tablist" aria-label="Secciones de la colección">
          <button type="button" role="tab" class="tab" class:active={tab === 'records'} aria-selected={tab === 'records'} onclick={() => (tab = 'records')}>Registros</button>
          <button type="button" role="tab" class="tab" class:active={tab === 'fields'} aria-selected={tab === 'fields'} onclick={() => (tab = 'fields')}>Campos</button>
          <button type="button" role="tab" class="tab" class:active={tab === 'api'} aria-selected={tab === 'api'} onclick={() => (tab = 'api')}>API</button>
          <button type="button" role="tab" class="tab" class:active={tab === 'advanced'} aria-selected={tab === 'advanced'} onclick={() => (tab = 'advanced')}>Avanzado</button>
        </div>

        <div class="mt-3">
          {#if tab === 'records'}
            <div class="stack">
              <div class="row">
                <div class="search-input" style="flex: 1; min-width: 200px;">
                  <Icon name="search" size={14} />
                  <input
                    class="input"
                    type="search"
                    placeholder='Filtrar, p. ej. titulo = "Hola"'
                    bind:value={query.filter}
                    aria-label="Filtrar documentos"
                    onkeydown={(e) => e.key === 'Enter' && searchRecords()}
                    oninput={(e) => { if (!e.currentTarget.value) searchRecords() }}
                  />
                </div>
                <input
                  class="input"
                  type="text"
                  placeholder="Orden (ej. -created)"
                  bind:value={query.sort}
                  aria-label="Orden"
                  onkeydown={(e) => e.key === 'Enter' && searchRecords()}
                  style="max-width: 170px;"
                />
                <select
                  class="input"
                  bind:value={query.limit}
                  aria-label="Registros por página"
                  title="Registros por página"
                  onchange={searchRecords}
                  style="max-width: 110px;"
                >
                  {#each [10, 25, 50, 100] as pageSize}
                    <option value={pageSize}>{pageSize} / pág.</option>
                  {/each}
                </select>
                <button type="button" class="btn btn-sm" onclick={searchRecords}>Buscar</button>
              </div>

              {#if recordsError}
                <div class="callout callout-danger">
                  <span>{recordsError}</span>
                  <span class="spacer"></span>
                  <button type="button" class="btn btn-sm" onclick={() => loadRecords()}>Reintentar</button>
                </div>
              {:else if recordsLoading}
                <StateBlock kind="loading" title="Cargando documentos…" />
              {:else if !records.length && (query.filter || query.sort)}
                <div class="center stack empty-records">
                  <p class="muted">Sin resultados para este filtro.</p>
                  <button type="button" class="btn" onclick={clearRecordQuery}>Limpiar filtro</button>
                </div>
              {:else if !records.length}
                <div class="center stack empty-records">
                  <p class="muted">No hay documentos todavía.</p>
                  <button type="button" class="btn btn-primary" onclick={() => openRecord()}>
                    <Icon name="plus" size={14} /> Añadir el primero
                  </button>
                </div>
              {:else}
                {#snippet sortHeader(key, label)}
                  <th aria-sort={sortState(key)}>
                    <button
                      type="button"
                      class="th-sort"
                      title={`Ordenar por ${label}`}
                      onclick={() => sortBy(key)}
                    >
                      <span>{label}</span>
                      {#if sortState(key)}
                        <span class="sort-arrow" aria-hidden="true">{query.sort.startsWith('-') ? '▼' : '▲'}</span>
                      {/if}
                    </button>
                  </th>
                {/snippet}
                <div class="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        {@render sortHeader('id', 'ID')}
                        {#each visibleFields as field (field.name)}
                          {@render sortHeader(field.name, fieldLabel(field.name))}
                        {/each}
                        {@render sortHeader('updated', 'Actualizado')}
                        <th>Acciones</th>
                      </tr>
                    </thead>
                    <tbody>
                      {#each records as record (record.id)}
                        <tr>
                          <td class="id-pill" title={record.id}>{truncate(record.id, 10)}</td>
                          {#each visibleFields as field (field.name)}
                            <td class="truncate">{recordCellValue(record, field)}</td>
                          {/each}
                          <td class="nowrap tiny muted">{formatDate(record.updated || record.updated_at || record.created || record.created_at)}</td>
                          <td>
                            <div class="row-actions">
                              <button type="button" class="btn btn-xs" onclick={() => openRecord(record)}>Editar</button>
                              <button type="button" class="btn btn-xs btn-danger" title={`Eliminar documento ${record.id}`} onclick={() => { deleteRecordTarget = record; deleteRecordOpen = true }}>Borrar</button>
                            </div>
                          </td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                </div>
                <div class="row">
                  <button type="button" class="btn btn-sm" onclick={prevPage} disabled={cursorStack.length === 0}>← Anterior</button>
                  <button type="button" class="btn btn-sm" onclick={nextPage} disabled={!nextCursor}>Siguiente →</button>
                  <span class="spacer"></span>
                  <span class="muted tiny">{records.length} en esta página</span>
                </div>
              {/if}
            </div>

          {:else if tab === 'fields'}
            <div class="stack">
              <p class="muted tiny">Los nuevos campos se guardan en <code>doketfire.yaml</code> y se aplican inmediatamente. No se admiten eliminaciones, renombrados ni cambios de tipo.</p>
              {#if schemaSaved}
                <div class="callout callout-info">Esquema guardado y campo activo.</div>
              {/if}
              {#if fieldDraft.length}
                <div class="table-wrap">
                  <table>
                    <thead><tr><th>Campo</th><th>Tipo</th><th>Obligatorio</th><th>Único</th><th>Restricciones</th></tr></thead>
                    <tbody>
                      {#each fieldDraft as field (field.name)}
                        <tr>
                          <td class="mono">{field.name}</td>
                          <td>{field.type || 'string'}</td>
                          <td>{field.required ? 'Sí' : 'No'}</td>
                          <td>{field.unique ? 'Sí' : 'No'}</td>
                          <td class="tiny muted">
                            {[
                              field.min != null ? `mín. ${field.min}` : '',
                              field.max != null ? `máx. ${field.max}` : '',
                              field.pattern ? `patrón ${field.pattern}` : '',
                            ].filter(Boolean).join(' · ') || '—'}
                          </td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                </div>
              {:else}
                <p class="muted tiny">Esta colección no tiene campos personalizados.</p>
              {/if}
              {#if detail.type !== 'auth'}
                <form class="card stack" style="padding: 14px;" onsubmit={(event) => { event.preventDefault(); addField() }}>
                  <h3>Añadir campo</h3>
                  <div class="row">
                    <label class="stack tiny" style="flex: 1; min-width: 150px;">
                      Nombre
                      <input class="input" bind:value={newFieldName} placeholder="nuevo_campo" required />
                    </label>
                    <label class="stack tiny" style="flex: 1; min-width: 150px;">
                      Tipo
                      <select
                        class="input"
                        bind:value={newFieldType}
                        onchange={(event) => {
                          if (event.currentTarget.value === 'blob') newFieldRequired = false
                        }}
                      >
                        {#each ['text', 'integer', 'real', 'boolean', 'timestamp', 'uuid', 'json', 'enum', 'blob'] as type}
                          <option value={type}>{type}</option>
                        {/each}
                      </select>
                    </label>
                  </div>
                  {#if newFieldType === 'enum'}
                    <label class="stack tiny">
                      Opciones (separadas por comas)
                      <input class="input" bind:value={newFieldEnum} placeholder="borrador, publicado, archivado" />
                    </label>
                  {/if}
                  {#if newFieldType !== 'blob'}
                    <label class="stack tiny">
                      Valor predeterminado {#if newFieldRequired}<span class="required-mark">*</span>{/if}
                      <input
                        class="input"
                        bind:value={newFieldDefault}
                        type={['integer', 'real', 'timestamp'].includes(newFieldType) ? 'number' : 'text'}
                        step={newFieldType === 'real' ? 'any' : undefined}
                        placeholder={newFieldType === 'boolean' ? 'true o false' : 'Opcional'}
                      />
                    </label>
                  {/if}
                  <label class="row tiny">
                    <input type="checkbox" bind:checked={newFieldRequired} disabled={newFieldType === 'blob'} />
                    Obligatorio (requiere un valor predeterminado válido para los registros existentes)
                  </label>
                  {#if newFieldType === 'blob'}
                    <p class="muted tiny">Los campos blob nuevos son opcionales; SQLite no admite valores predeterminados blob.</p>
                  {/if}
                  <div>
                    <button class="btn btn-primary" type="submit" disabled={savingField}>
                      {savingField ? 'Guardando…' : 'Guardar campo'}
                    </button>
                  </div>
                </form>
              {/if}
            </div>

          {:else if tab === 'api'}
            <ApiReference
              collection={detail.name}
              type={detail.type}
              fields={detail.fields || []}
              onProbe={() =>
                api(`/api/collections/${encodeURIComponent(detail.name)}/records`, {
                  params: { limit: 5 },
                })}
            />
          {:else if tab === 'advanced'}
            <div class="stack">
              <p class="muted tiny">Las reglas, índices y cascadas se definen en <code>doketfire.yaml</code>. Esta vista es de solo lectura.</p>

              <details class="adv-box" open>
                <summary>Acceso desde tu aplicación</summary>
                <div class="stack mt-2">
                  <p class="muted tiny">Quién puede hacer cada operación. Los superusuarios siempre tienen acceso.</p>
                  {#each ruleOps as [op, label] (op)}
                    <div class="row access-row">
                      <span class="access-label">{label}</span>
                      <span class="tiny">
                        {#if !Object.prototype.hasOwnProperty.call(detail.rules || {}, op)}
                          Solo superusuarios
                        {:else if accessDraft[op]?.mode === 'public'}
                          Público
                        {:else if accessDraft[op]?.mode === 'auth'}
                          Usuarios con sesión
                        {:else}
                          <code>{accessDraft[op]?.expr || detail.rules[op]}</code>
                        {/if}
                      </span>
                    </div>
                  {/each}
                </div>
              </details>

              <details class="adv-box">
                <summary>Índices</summary>
                <div class="stack mt-2">
                  {#each indexDraft as idx (idx.name)}
                    <div class="row">
                      <span class="mono tiny">{idx.name}</span>
                      <span class="muted tiny">
                        {(idx.fields || []).map((f) => f.name).join(', ') || idx.field || '—'}
                        {idx.unique ? '· único' : ''}
                        {idx.where ? `· ${idx.where}` : ''}
                      </span>
                    </div>
                  {:else}
                    <p class="muted tiny">Sin índices.</p>
                  {/each}
                </div>
              </details>

              <details class="adv-box">
                <summary>Borrado en cascada</summary>
                <div class="stack mt-2">
                  {#each cascadeDraft as item, index (index)}
                    <div class="row">
                      <span class="mono tiny">{item.collection}.{item.field}</span>
                      {#if item.onDelete}<span class="muted tiny">on delete {item.onDelete}</span>{/if}
                    </div>
                  {:else}
                    <p class="muted tiny">Sin reglas de cascada.</p>
                  {/each}
                </div>
              </details>
            </div>
          {/if}
        </div>
      {/if}
    </section>
  </div>
</div>

<Modal bind:open={recordOpen} title={recordMode === 'create' ? (detail?.type === 'auth' ? 'Nuevo usuario' : 'Nuevo documento') : 'Editar documento'} subtitle={recordMode === 'edit' ? `ID ${recordId}` : detail?.name} wide>
  <form id="record-form" class="form-stack" onsubmit={(e) => { e.preventDefault(); saveRecord() }}>
    {#if formFields.length}
      <p class="muted tiny">Los campos con <span class="required-mark">*</span> son obligatorios.</p>
      <div class="form-grid">
        {#if detail?.type === 'auth' && recordMode === 'create'}
          <div class="field field-full">
            <label class="field-label" for="rec-password">Contraseña <span class="required-mark">*</span></label>
            <input id="rec-password" class="input" type="password" autocomplete="new-password" bind:value={recordValues.password} />
            <span class="field-hint">Mínimo 8 caracteres.</span>
          </div>
        {/if}
        {#each formFields as field (field.name)}
          <div class="field" class:field-full={field.kind === 'json'}>
            <label class="field-label" for={`rec-${field.name}`}>
              {field.label}
              {#if field.required}<span class="required-mark">*</span>{/if}
            </label>
            {#if field.kind === 'bool'}
              <label class="checkbox-row" for={`rec-${field.name}`}>
                <input id={`rec-${field.name}`} type="checkbox" bind:checked={recordValues[field.name]} />
                <span>Sí</span>
              </label>
            {:else if field.kind === 'enum'}
              <select id={`rec-${field.name}`} class="input" bind:value={recordValues[field.name]}>
                <option value="">—</option>
                {#each field.enum || [] as option (option)}
                  <option value={option}>{option}</option>
                {/each}
              </select>
            {:else if field.kind === 'relation'}
              <select id={`rec-${field.name}`} class="input" bind:value={recordValues[field.name]} disabled={relationLoading}>
                <option value="">{relationLoading ? 'Cargando…' : '—'}</option>
                {#each relationItems(field) as item (item.id)}
                  <option value={item[field.ref.field || 'id']}>
                    {truncate(relationLabel(item, relationOptions[relationCollectionName(field.ref.table)]?.labelField), 80)}
                  </option>
                {/each}
              </select>
              {#if relationErrors.all}<span class="field-hint field-error">{relationErrors.all}</span>{/if}
            {:else if field.kind === 'timestamp'}
              <input
                id={`rec-${field.name}`}
                class="input"
                type="datetime-local"
                step="0.001"
                bind:value={recordValues[field.name]}
              />
              <span class="field-hint">Se guarda en UTC.</span>
            {:else if field.kind === 'json'}
              <textarea id={`rec-${field.name}`} class="textarea code-input" rows={4} bind:value={recordValues[field.name]} placeholder="Objeto JSON, por ejemplo con clave y valor"></textarea>
            {:else if field.kind === 'number'}
              <input
                id={`rec-${field.name}`}
                class="input"
                type="number"
                step="any"
                min={field.min ?? undefined}
                max={field.max ?? undefined}
                bind:value={recordValues[field.name]}
                placeholder="0"
              />
            {:else}
              <input
                id={`rec-${field.name}`}
                class="input"
                type="text"
                minlength={field.kind === 'text' ? field.min ?? undefined : undefined}
                maxlength={field.kind === 'text' ? field.max ?? undefined : undefined}
                pattern={field.kind === 'text' ? field.pattern || undefined : undefined}
                bind:value={recordValues[field.name]}
                placeholder={field.kind === 'array' ? 'Uno, dos, tres' : field.kind === 'file' ? 'Contenido base64' : ''}
              />
              {#if field.kind === 'array'}<span class="field-hint">Separa los valores con comas.</span>{/if}
            {/if}
            {#if recordErrors[field.name]}<p class="field-error">{recordErrors[field.name]}</p>{/if}
          </div>
        {/each}
      </div>
      {#if detail?.type === 'auth' && recordMode === 'edit'}
        <div class="callout callout-info">
          <span>Para cambiar la contraseña, usa la sección <strong>Usuarios</strong>.</span>
        </div>
      {/if}
    {:else}
      <div class="callout callout-info">
        <span>Esta colección no tiene campos. Puedes guardar un objeto JSON libre. Para añadir campos, edita <code>doketfire.yaml</code> y reinicia el servidor.</span>
      </div>
      <textarea class="textarea code-input" rows={10} bind:value={recordJson} placeholder="Contenido JSON del documento"></textarea>
    {/if}
    <div class="row">
      <button type="button" class="btn" onclick={() => (recordOpen = false)}>Cancelar</button>
      <span class="spacer"></span>
      <button type="submit" class="btn btn-primary" disabled={savingRecord}>
        {#if savingRecord}<span class="spinner" aria-hidden="true"></span>{/if}
        Guardar
      </button>
    </div>
  </form>
</Modal>

<ConfirmDialog
  bind:open={deleteRecordOpen}
  title="Eliminar documento"
  message={`¿Eliminar definitivamente el documento ${deleteRecordTarget?.id || ''}?`}
  confirmLabel="Eliminar documento"
  danger={true}
  onConfirm={deleteRecord}
  onCancel={() => { deleteRecordTarget = null; deleteRecordOpen = false }}
/>

<style>
  .list-stack { gap: 4px; }
  .collection-btn { justify-content: flex-start; text-align: left; }
  .empty-records { padding: 28px 12px; }
  .welcome {
    display: flex; flex-direction: column; align-items: center; justify-content: center;
    gap: 10px; padding: 48px 24px; min-height: 300px;
  }
  .welcome h2 { font-size: 20px; }
  .welcome p { max-width: 460px; line-height: 1.6; }
  .schema-snippet {
    max-width: 520px; margin-top: 6px; padding: 12px 14px;
    text-align: left; overflow-x: auto;
    border: 1px solid var(--border); border-radius: var(--radius-sm);
    background: var(--bg-elevated); color: var(--text); font-size: 12px; line-height: 1.6;
  }
  .welcome-icon {
    display: grid; place-items: center; width: 56px; height: 56px;
    border-radius: 16px; background: var(--brand-soft); color: var(--brand);
  }
  .required-mark { color: var(--danger); font-weight: 700; }
  .th-sort {
    display: inline-flex; align-items: center; gap: 4px;
    background: none; border: 0; padding: 0;
    font: inherit; color: inherit; cursor: pointer;
  }
  .th-sort:hover { color: var(--text); }
  .sort-arrow { font-size: 9px; line-height: 1; }
  .adv-box { border: 1px solid var(--border); border-radius: var(--radius-sm); padding: 10px 12px; background: var(--bg-elevated); }
  .adv-box summary { cursor: pointer; font-weight: 600; font-size: 13px; }
  .access-row { align-items: center; }
  .access-label { width: 96px; flex: 0 0 96px; font-size: 13px; color: var(--text-muted); }
  @media (max-width: 640px) {
    .access-row { flex-direction: column; align-items: stretch; }
    .access-label { width: auto; }
  }
</style>