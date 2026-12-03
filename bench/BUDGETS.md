# Presupuestos de release v1.0

Este documento es la fuente de verdad de los presupuestos de release. Separa lo que mide el arnés de Gate 0 (`bench/RESULTS.md`) de lo que se mide con otros arneses o de forma manual, para no atribuir al generador cifras que no produce.

> Última revisión: 2026-12-02. Las cifras de esta tabla son mediciones puntuales en el entorno de desarrollo; no son una promesa absoluta de rendimiento.

## Estado

| Métrica | Presupuesto | Última medición | Estado | Fuente |
|---|---:|---:|---|---|
| p95 lista indexada 100k | < 50 ms | Bbolt 0.099 ms · SQLite 0.228 ms | ✅ | `bench/RESULTS.md` (arnés Gate 0) |
| Binario SQLite aislado | < 50 MB | 9.43 MiB | ✅ | `bench/RESULTS.md` (build `sqlite-only`) |
| CRUD/lista local 10k | < 20 ms/op | 11.19 ms/op (1 run, 3 iteraciones) | ✅ | `go test ./internal/query -run '^$' -bench '^BenchmarkList10k$' -benchtime=3x` |
| Cobertura authz | > 90 % | 90.9 % de sentencias | ✅ | `go test ./internal/policy -cover` |
| RAM idle | < 100 MB | No medida | pendiente | Requiere instrumentar el proceso `serve` en reposo. |
| SSE 1k conexiones p95 | < 250 ms | No medida | pendiente | Requiere un arnés de carga SSE con 1.000 conexiones. |
| Restore completo | < 30 min | No medido | pendiente | Requiere un backup de tamaño representativo y un cronómetro. |

## Cómo reproducir las mediciones actuales

```powershell
# Producto
cd doketfire
go test ./internal/query -run '^$' -bench '^BenchmarkList10k$' -benchtime=3x
go test ./internal/policy -cover

# Gate 0
cd bench
go run . -records 100000 -out RESULTS.md -json RESULTS.json
```

## Reglas

- Una fila solo puede marcarse ✅ si la columna de fuente incluye el comando o el informe que la produjo.
- Las mediciones manuales deben indicar fecha y entorno; si cambia el código del camino caliente, se vuelven a medir.
- El informe generado por `bench` no incluye filas manuales: solo lista los presupuestos que midió en esa ejecución y remite aquí.
- `pendiente` significa que no hay medición publicada; no significa que el presupuesto se cumpla por inferencia.
