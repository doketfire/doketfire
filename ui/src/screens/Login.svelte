<script>
  import { api } from '../lib/api.js'
  import { notify } from '../lib/stores.js'
  import Icon from '../lib/components/Icon.svelte'
  import StateBlock from '../lib/components/StateBlock.svelte'

  let { setup = false, title = 'Doketfire', onSuccess = null } = $props()

  let email = $state('')
  let password = $state('')
  let error = $state('')
  let busy = $state(false)
  let isSetup = $state(false)
  let showPassword = $state(false)

  $effect(() => {
    isSetup = setup
  })

  async function submit(event) {
    event.preventDefault()
    error = ''
    if (!email.trim() || !password) {
      error = 'Introduce el correo electrónico y la contraseña.'
      return
    }
    if (isSetup && password.length < 8) {
      error = 'La contraseña debe tener al menos 8 caracteres.'
      return
    }
    busy = true
    try {
      if (isSetup) {
        await api('/api/auth/register', {
          method: 'POST',
          auth: false,
          body: { email: email.trim(), password },
        })
      }
      const raw = await api('/api/auth/login', {
        method: 'POST',
        auth: false,
        body: { email: email.trim(), password },
      })
      const session = {
        token: raw?.tokens?.access_token ?? raw?.token ?? '',
        refreshToken: raw?.tokens?.refresh_token ?? raw?.refreshToken ?? raw?.refresh ?? '',
        email: email.trim(),
        record: raw?.user ?? raw?.record ?? null,
      }
      password = ''
      await onSuccess?.(session)
    } catch (err) {
      error =
        err?.code === 'rate_limited'
          ? 'Demasiados intentos de autenticación. Espera un minuto y vuelve a intentarlo.'
          : err instanceof Error
            ? err.message
            : String(err)
      if (err?.code === 'setup_complete') {
        isSetup = false
        notify('El superusuario ya existe. Inicia sesión.', 'info')
      } else {
        notify(error, 'error')
      }
    } finally {
      busy = false
    }
  }
</script>

<main class="auth-layout">
  <div class="auth-card">
    <div class="auth-head">
      <div class="auth-logo" aria-hidden="true">DK</div>
      <h1>{isSetup ? 'Configuración inicial' : 'Bienvenido de nuevo'}</h1>
      <p class="auth-subtitle">
        {isSetup
          ? 'Crea el primer superusuario de esta instancia.'
          : `Accede al panel de administración de ${title}.`}
      </p>
    </div>

    {#if isSetup}
      <div class="callout callout-info mb-2">
        <span aria-hidden="true">ℹ</span>
        <span>Esta pantalla se desactiva permanentemente tras crear el superusuario.</span>
      </div>
    {/if}

    <form class="form-stack" onsubmit={submit}>
      <div class="field">
        <label class="field-label" for="auth-email">Correo electrónico</label>
        <input
          id="auth-email"
          class="input"
          type="email"
          inputmode="email"
          autocomplete="username"
          placeholder="admin@ejemplo.com"
          bind:value={email}
          required
        />
      </div>
      <div class="field">
        <label class="field-label" for="auth-password">
          Contraseña{isSetup ? ' (mínimo 8 caracteres)' : ''}
        </label>
        <div class="password-wrap">
          <input
            id="auth-password"
            class="input"
            type={showPassword ? 'text' : 'password'}
            autocomplete={isSetup ? 'new-password' : 'current-password'}
            placeholder="••••••••"
            minlength={isSetup ? 8 : undefined}
            bind:value={password}
            required
          />
          <button
            type="button"
            class="password-toggle"
            aria-pressed={showPassword}
            aria-label={showPassword ? 'Ocultar contraseña' : 'Mostrar contraseña'}
            title={showPassword ? 'Ocultar contraseña' : 'Mostrar contraseña'}
            onclick={() => (showPassword = !showPassword)}
          >
            <Icon name="eye" size={16} />
          </button>
        </div>
      </div>

      {#if error}
        <StateBlock kind="inline" title={error} />
      {/if}

      <button class="btn btn-primary btn-block" type="submit" disabled={busy}>
        {#if busy}<span class="spinner" aria-hidden="true"></span>{/if}
        {isSetup ? 'Crear superusuario' : 'Iniciar sesión'}
      </button>
    </form>
  </div>
</main>

<style>
  .password-wrap { position: relative; }
  .password-wrap .input { padding-right: 40px; }
  .password-toggle {
    position: absolute; right: 4px; top: 50%; transform: translateY(-50%);
    width: 28px; height: 28px; display: grid; place-items: center;
    border: 0; border-radius: var(--radius-sm);
    background: transparent; color: var(--text-muted);
  }
  .password-toggle:hover { color: var(--text); background: var(--bg-hover); }
</style>
