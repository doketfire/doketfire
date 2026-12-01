<script>
  import { onMount } from 'svelte'
  import { api, downloadBlob } from '../lib/api.js'
  import { formatBytes, formatDate, truncate } from '../lib/format.js'
  import { notify } from '../lib/stores.js'
  import Icon from '../lib/components/Icon.svelte'
  import StateBlock from '../lib/components/StateBlock.svelte'
  import ConfirmDialog from '../lib/components/ConfirmDialog.svelte'

  let collections = $state([])
  let selectedCollection = $state('')
  let detail = $state(null)
  let records = $state([])
  let selectedRecord = $state('')
  let files = $state([])
  let loading = $state(false)
  let filesLoading = $state(false)
  let error = $state('')
  let bucket = $state('')
  let selectedFile = $state(null)
  let uploading = $state(false)
  let deleteOpen = $state(false)
  let deleteTarget = $state(null)

  function recordLabel(record) {
    return record.title || record.name || record.email || record.id
  }

  async function loadCollections() {
    try {
      const data = await api('/api/admin/collections', { key: 'files-collections' })
      collections = data?.items || []
      if (!selectedCollection && collections.length) selectedCollection = collections[0].name
      await loadData()
    } catch (err) {
      error = err instanceof Error ? err.message : String(err)
    }
  }

  async function loadData() {
    if (!selectedCollection) return
    loading = true
    error = ''
    try {
      const [d, page] = await Promise.all([
        api(`/api/admin/collections/${encodeURIComponent(selectedCollection)}`, {
          key: `files-detail-${selectedCollection}`,
        }),
        api(
          `/api/admin/collections/${encodeURIComponent(selectedCollection)}/records?limit=200`,
          { key: `files-records-${selectedCollection}` },
        ),
      ])
      detail = d
      records = page?.items || []
      if (!records.some((record) => record.id === selectedRecord)) {
        selectedRecord = records[0]?.id || ''
      }
      await loadFiles()
    } catch (err) {
      error = err instanceof Error ? err.message : String(err)
      files = []
      records = []
    } finally {
      loading = false
    }
  }

  async function loadFiles() {
    if (!selectedRecord) {
      files = []
      return
    }
    filesLoading = true
    try {
      const data = await api(
        `/api/collections/${encodeURIComponent(selectedCollection)}/records/${encodeURIComponent(selectedRecord)}/files`,
        { key: `files-list-${selectedCollection}-${selectedRecord}` },
      )
      files = Array.isArray(data?.files) ? data.files : []
    } catch (err) {
      files = []
      notify(err instanceof Error ? err.message : String(err), 'error')
    } finally {
      filesLoading = false
    }
  }

  function changeCollection() {
    selectedRecord = ''
    loadData()
  }

  async function upload() {
    if (!selectedFile || !selectedRecord) {
      notify('Selecciona un documento y un archivo', 'error')
      return
    }
    uploading = true
    try {
      const form = new FormData()
      form.append('file', selectedFile)
      if (bucket.trim()) form.append('bucket', bucket.trim())
      await api(
        `/api/collections/${encodeURIComponent(selectedCollection)}/records/${encodeURIComponent(selectedRecord)}/files`,
        { method: 'POST', body: form },
      )
      notify('Archivo subido correctamente', 'success')
      selectedFile = null
      await loadFiles()
    } catch (err) {
      notify(err instanceof Error ? err.message : String(err), 'error')
    } finally {
      uploading = false
    }
  }

  async function download(file) {
    try {
      await downloadBlob(`/api/files/${encodeURIComponent(file.id)}`, file.original_name || file.name)
      notify('Descarga iniciada', 'success')
    } catch (err) {
      notify(err instanceof Error ? err.message : String(err), 'error')
    }
  }

  async function removeFile() {
    if (!deleteTarget) return
    try {
      await api(`/api/files/${encodeURIComponent(deleteTarget.id)}`, { method: 'DELETE' })
      notify('Archivo eliminado', 'success')
      deleteOpen = false
      deleteTarget = null
      await loadFiles()
    } catch (err) {
      notify(err instanceof Error ? err.message : String(err), 'error')
    }
  }

  onMount(loadCollections)
</script>

<div class="stack">
  <div class="page-head">
    <div class="page-title">
      <h1>Archivos</h1>
      <p class="page-subtitle">Sube, descarga y elimina archivos adjuntos a los documentos.</p>
    </div>
    <div class="page-actions">
      <select class="select" bind:value={selectedCollection} onchange={changeCollection} aria-label="Colección">
        {#each collections as col (col.name)}<option value={col.name}>{col.name}</option>{/each}
        {#if !collections.length}<option value="">Sin colecciones</option>{/if}
      </select>
      <button type="button" class="btn btn-sm" onclick={loadData}><Icon name="refresh" size={14} /> Actualizar</button>
    </div>
  </div>

  {#if error}
    <StateBlock kind="error" title="No se pudieron cargar los archivos" detail={error} onRetry={loadData} />
  {:else}
    <section class="card">
      <div class="card-head">
        <div class="card-title-group">
          <h2>Subir archivo</h2>
          <p class="muted tiny">El archivo se asocia al documento seleccionado. El bucket es opcional.</p>
        </div>
      </div>
      <div class="card-body">
        <div class="row">
          <div class="field">
            <span class="field-label">Documento destino</span>
            <select class="select" bind:value={selectedRecord} onchange={loadFiles} aria-label="Documento destino">
              <option value="">Selecciona un documento</option>
              {#each records as record (record.id)}
                <option value={record.id}>{truncate(recordLabel(record), 36)}</option>
              {/each}
            </select>
          </div>
          <div class="field">
            <span class="field-label">Bucket</span>
            <input class="input" type="text" bind:value={bucket} placeholder="default" aria-label="Bucket" />
          </div>
          <div class="field">
            <span class="field-label">Archivo</span>
            <input class="input" type="file" onchange={(e) => (selectedFile = e.currentTarget.files?.[0] || null)} aria-label="Archivo a subir" />
          </div>
          <button type="button" class="btn btn-primary" onclick={upload} disabled={uploading || !selectedFile || !selectedRecord}>
            {#if uploading}<span class="spinner" aria-hidden="true"></span>{:else}<Icon name="upload" size={14} />{/if}
            Subir
          </button>
        </div>
        {#if detail?.name}
          <p class="muted tiny mt-2">Colección <code>{detail.name}</code> · {records.length} documentos cargados</p>
        {/if}
      </div>
    </section>

    <section class="card">
      <div class="card-head">
        <div class="card-title-group">
          <h2>{files.length} {files.length === 1 ? 'archivo' : 'archivos'}</h2>
          <p class="muted tiny">
            {selectedRecord ? `Documento ${truncate(selectedRecord, 20)}` : 'Selecciona un documento para ver sus archivos.'}
          </p>
        </div>
      </div>
      <div class="card-body">
        {#if loading || filesLoading}
          <StateBlock kind="loading" title="Cargando archivos…" />
        {:else if !selectedRecord}
          <StateBlock kind="empty" title="Sin documento seleccionado" detail="Elige un documento para consultar sus archivos." />
        {:else if !files.length}
          <StateBlock kind="empty" title="Sin archivos" detail="Este documento todavía no tiene archivos adjuntos." />
        {:else}
          <div class="table-wrap">
            <table>
              <thead><tr><th>Archivo</th><th>Tipo</th><th>Tamaño</th><th>Bucket</th><th>Subido</th><th>Acciones</th></tr></thead>
              <tbody>
                {#each files as file (file.id)}
                  <tr>
                    <td class="mono tiny wrap-text" title={file.original_name}>{file.original_name || file.name}</td>
                    <td class="tiny muted">{file.content_type || '—'}</td>
                    <td class="tiny nowrap">{formatBytes(file.size)}</td>
                    <td class="tiny muted">{file.bucket || 'default'}</td>
                    <td class="tiny muted nowrap">{formatDate(file.created_at)}</td>
                    <td>
                      <div class="row-actions">
                        <button type="button" class="btn btn-xs" onclick={() => download(file)}><Icon name="download" size={12} /> Descargar</button>
                        <button type="button" class="btn btn-xs btn-danger" onclick={() => { deleteTarget = file; deleteOpen = true }}>Eliminar</button>
                      </div>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </div>
    </section>
  {/if}
</div>

<ConfirmDialog
  bind:open={deleteOpen}
  title="Eliminar archivo"
  message={`¿Eliminar "${deleteTarget?.original_name || deleteTarget?.name || ''}"? Esta acción no se puede deshacer.`}
  confirmLabel="Eliminar archivo"
  danger={true}
  onConfirm={removeFile}
/>
