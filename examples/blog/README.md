# Blog Example

Ejemplo declarativo de `doketfire.yaml` para un blog con `posts`, `comments` y referencias a `users` (`_dk_users`).

## Qué define

- **`posts`**: título, slug único con regex, contenido, flag `published`, referencia `author_id -> users.id`, estado `enum` (`draft` / `published`), índices compuestos y parciales, reglas CEL por acción y `realtime: true`.
- **`comments`**: referencia `post_id -> posts.id`, referencia `author_id -> users.id`, cuerpo validado (`1..2000`), índices por post/fecha y autor, y reglas CEL.
- **Tabla `users`**: en `doketfire.yaml` no se declara `tables.users`; el alias `references: users.id` apunta a la tabla del sistema `_dk_users`.

## Archivos

- `doketfire.yaml`: schema declarativo (fuente de verdad de las tablas).
- `config.yaml`: configuración de runtime opcional (servidor, SQLite, auth y storage). No declara tablas.

## Ejecutar

```bash
# Desde la raíz del repo, compila el panel y el binario una vez.
cd ui
bun install --frozen-lockfile
bun run build
cd ..
go build -o doketfire ./cmd/doketfire

# Desde esta carpeta:
cd examples/blog
../../doketfire check -config config.yaml
../../doketfire superuser -config config.yaml -email admin@example.com -password 'una-contraseña-larga'
../../doketfire serve -config config.yaml
```

El panel queda en `http://127.0.0.1:8090/_/` y la API en `http://127.0.0.1:8090/api/`.

Si no pasas `-config`, el binario usa los valores por defecto y busca el schema en `./doketfire.yaml`; `config.yaml` solo hace explícitos el puerto, la base de datos y el storage del ejemplo.
