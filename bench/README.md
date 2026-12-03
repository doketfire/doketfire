# Benchmarks SQLite

Este directorio mide el rendimiento de la implementación SQLite de Doketfire. Es una herramienta de validación; no define el contrato HTTP ni reemplaza las pruebas de integración del producto.

## Carga medida

- Inserción por lotes de un dataset determinista.
- Lectura por clave primaria.
- Lista indexada de registros publicados con cursor.
- Conteo de registros publicados.
- Actualización por clave primaria.

El dataset predeterminado contiene 100.000 registros con ULID, texto, booleanos y timestamps UTC en milisegundos.

## Ejecución

```powershell
cd bench
go run . -engines sqlite -records 100000 -out RESULTS.md -json RESULTS.json
```

Ejecución corta:

```powershell
go run . -engines sqlite -records 10000 -point-reads 200 -lists 100 -counts 10 -updates 100
```

Los presupuestos de release y sus comandos de reproducción están en [BUDGETS.md](BUDGETS.md).

## Límites

Las cifras dependen de hardware, sistema de archivos y caché. Este arnés no mide panel, autenticación, autorización, SSE ni rendimiento de red; esas áreas se validan con sus pruebas y mediciones específicas.
