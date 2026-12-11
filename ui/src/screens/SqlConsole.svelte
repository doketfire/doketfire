<script>
  import { api, errorMessage } from '../lib/api.js'
  import Icon from '../lib/components/Icon.svelte'
  import StateBlock from '../lib/components/StateBlock.svelte'

  // Mismo prefijo que el tema del panel ('dp.theme' en App.svelte).
  const HISTORY_KEY = 'dp.sql-history'
  const HISTORY_LIMIT = 10

  let sql = $state('')
  let paramsText = $state('')
  let showParams = $state(false)
  let paramsError = $state('')
  let result = $state(null)
  let error = $state('')
  let running = $state(false)
  let history = $state(loadHistory())
  let textareaEl

  const canRun = $derived(sql.trim().length > 0 && !running)
  const columns = $derived(Array.isArray(result?.columns) ? result.columns : null)
  const rows = $derived(Array.isArray(result?.rows) ? result.rows : [])
  const affected = $derived(typeof result?.affected === 'number' ? result.affected : null)

  function loadHistory() {
    try {
      const parsed = JSON.parse(localStorage.getItem(HISTORY_KEY) || '[]')
      if (!Array.isArray(parsed)) return []
      return parsed
        .filter((entry) => entry && typeof entry.sql === 'string')
        .map((entry) => ({ sql: entry.sql, params: typeof entry.params === 'string' ? entry.params : '' }))
        .slice(0, HISTORY_LIMIT)
    } catch {
      return []
    }
  }

  function persistHistory(next) {
    try {
      localStorage.setItem(HISTORY_KEY, JSON.stringify(next))
    } catch {}
  }

  function rememberHistory(query, params) {
    const entry = { sql: query, params }
    history = [entry, ...history.filter((item) => !(item.sql === query && item.params === params))].slice(0, HISTORY_LIMIT)
    persistHistory(history)
  }

  function clearHistory() {
    history = []
    try {
      localStorage.removeItem(HISTORY_KEY)
    } catch {}
  }

  function refill(entry) {
    sql = entry.sql
    paramsText = entry.params || ''
    showParams = Boolean(paramsText)
    paramsError = ''
    error = ''
    result = null
    textareaEl?.focus()
  }

  function parseParams() {
    const text = paramsText.trim()
    if (!text) return { ok: true, value: [] }
    try {
      const value = JSON.parse(text)
      if (!Array.isArray(value)) {
        return { ok: false, error: 'Los parámetros deben ser una lista JSON, por ejemplo ["valor", 42].' }
      }
      return { ok: true, value }
    } catch (err) {
      return { ok: false, error: `Parámetros JSON inválidos: ${err instanceof Error ? err.message : String(err)}` }
    }
  }

  function formatCell(cell) {
    if (cell === null || cell === undefined) return 'NULL'
    if (typeof cell === 'object') return JSON.stringify(cell)
    return String(cell)
  }

  function preview(text) {
    const flat = String(text).replace(/\s+/g, ' ').trim()
    return flat.length > 90 ? `${flat.slice(0, 90)}…` : flat
  }

  async function run() {
    if (!canRun) return
    const parsed = parseParams()
    if (!parsed.ok) {
      paramsError = parsed.error
      showParams = true
      return
    }
    paramsError = ''
    error = ''
    result = null
    running = true
    const query = sql.trim()
    try {
      const data = await api('/api/admin/sql', {
        method: 'POST',
        body: { sql: query, params: parsed.value },
      })
      result = data ?? {}
      rememberHistory(query, paramsText.trim())
    } catch (err) {
      error = errorMessage(err)
    } finally {
      running = false
    }
  }

  function onSqlKeydown(event) {
    if ((event.ctrlKey || event.metaKey) && event.key === 'Enter') {
      event.preventDefault()
      run()
    }
  }

  function onSubmit(event) {
    event.preventDefault()
    run()
  }
</script>

<div class="stack">
  <div class="page-head">
    <div class="page-title">
      <h1>Consola SQL</h1>
      <p class="page-subtitle">Ejecuta SQL directamente contra la base de datos. Requiere el rol de superusuario.</p>
    </div>
  </div>

  <section class="card">
    <div class="card-head">
      <div class="card-title-group">
        <h2>Consulta</h2>
        <p class="muted tiny">Las sentencias de escritura (INSERT, UPDATE, DELETE…) modifican los datos inmediatamente.</p>
      </div>
    </div>
    <form onsubmit={onSubmit}>
      <div class="card-body stack">
        <div class="field">
          <label class="field-label" for="sql-input">SQL</label>
          <textarea
            id="sql-input"
            bind:this={textareaEl}
            class="textarea code-input"
            rows="8"
            spellcheck="false"
            bind:value={sql}
            onkeydown={onSqlKeydown}
            placeholder="SELECT * FROM tu_tabla LIMIT 10;"
          ></textarea>
          <p class="field-hint">Ctrl+Enter (o Cmd+Enter) para ejecutar.</p>
        </div>

        <div>
          <button
            type="button"
            class="btn btn-ghost btn-sm"
            aria-expanded={showParams}
            onclick={() => (showParams = !showParams)}
          >
            <span class="toggle-icon" class:open={showParams} aria-hidden="true"><Icon name="chevron" size={13} /></span>
            Parámetros (opcional)
          </button>
          {#if showParams}
            <div class="field param-field">
              <label class="field-label" for="sql-params">Parámetros JSON</label>
              <input
                id="sql-params"
                class="input code-input"
                type="text"
                autocomplete="off"
                spellcheck="false"
                bind:value={paramsText}
                oninput={() => (paramsError = '')}
                placeholder='["valor", 42]'
                aria-invalid={paramsError ? true : undefined}
                aria-describedby={paramsError ? 'sql-params-error' : undefined}
              />
              {#if paramsError}
                <p id="sql-params-error" class="field-error" role="alert">{paramsError}</p>
              {:else}
                <p class="field-hint">Lista JSON posicional para los marcadores ? de la consulta. Vacío = sin parámetros.</p>
              {/if}
            </div>
          {/if}
        </div>
      </div>
      <div class="card-foot row">
        <span class="muted tiny">Solo superusuario · POST /api/admin/sql</span>
        <span class="spacer"></span>
        <button type="submit" class="btn btn-primary" disabled={!canRun}>
          {#if running}
            <span class="spinner" aria-hidden="true"></span><span>Ejecutando…</span>
          {:else}
            <Icon name="play" size={13} /><span>Ejecutar</span>
          {/if}
        </button>
      </div>
    </form>
  </section>

  <section class="card">
    <div class="card-head">
      <div class="card-title-group">
        <h2>Resultados</h2>
      </div>
      {#if columns?.length}
        <span class="badge">{rows.length} {rows.length === 1 ? 'fila' : 'filas'}</span>
      {/if}
    </div>
    <div class="card-body stack">
      {#if running}
        <StateBlock kind="loading" title="Ejecutando consulta…" />
      {:else if error}
        <div class="callout callout-danger wrap-text" role="alert">{error}</div>
      {:else if !result}
        <StateBlock kind="empty" title="Sin resultados" detail="Escribe una consulta y pulsa «Ejecutar»." />
      {:else if affected !== null && !columns?.length}
        <div class="callout callout-success" role="status">Filas afectadas: {affected}</div>
      {:else if columns?.length}
        {#if result.truncated}
          <div class="callout callout-warn" role="status">Resultado truncado: el servidor solo devolvió las primeras {rows.length} filas.</div>
        {/if}
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                {#each columns as column, colIndex (colIndex)}<th title={column}>{column}</th>{/each}
              </tr>
            </thead>
            <tbody>
              {#each rows as row, rowIndex (rowIndex)}
                <tr>
                  {#each row as cell, colIndex (colIndex)}
                    <td class="mono" title={formatCell(cell)}>
                      {#if cell === null || cell === undefined}<span class="null-cell">NULL</span>{:else}{formatCell(cell)}{/if}
                    </td>
                  {/each}
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
        {#if rows.length === 0}
          <p class="muted tiny">La consulta no devolvió filas.</p>
        {/if}
      {:else}
        <StateBlock kind="empty" title="Sin resultados" detail="La consulta no devolvió filas ni filas afectadas." />
      {/if}
    </div>
  </section>

  {#if history.length}
    <section class="card">
      <div class="card-head">
        <div class="card-title-group">
          <h2>Recientes</h2>
          <p class="muted tiny">Últimas consultas ejecutadas en este navegador. Pulsa una para volver a escribirla.</p>
        </div>
        <button type="button" class="btn btn-sm btn-ghost" onclick={clearHistory}>
          <Icon name="trash" size={13} /> Limpiar
        </button>
      </div>
      <div class="card-body">
        <div class="history-list">
          {#each history as entry, entryIndex (entryIndex)}
            <button type="button" class="btn history-item" title={entry.sql} onclick={() => refill(entry)}>
              <span class="mono truncate">{preview(entry.sql)}</span>
            </button>
          {/each}
        </div>
      </div>
    </section>
  {/if}
</div>

<style>
  .param-field { margin-top: 8px; max-width: 560px; }
  .toggle-icon { display: inline-flex; transition: transform 0.15s ease; }
  .toggle-icon.open { transform: rotate(90deg); }
  .callout-success { background: var(--success-soft); border-color: transparent; color: var(--success); }
  .null-cell { color: var(--text-faint); }
  .history-list { display: flex; flex-direction: column; gap: 6px; }
  .history-item { width: 100%; justify-content: flex-start; overflow: hidden; }
  .history-item .truncate { min-width: 0; }
</style>
