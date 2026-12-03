# Presupuestos de release

Última revisión: 2026-12-02. Las cifras son mediciones puntuales; el presupuesto solo se considera verificado si tiene fuente y comando reproducible.

| Métrica | Presupuesto | Última medición | Estado | Fuente |
|---|---:|---:|---|---|
| p95 lista indexada 100k | < 50 ms | 0.228 ms | ✅ | `bench/RESULTS.md` |
| Binario SQLite aislado | < 50 MB | 9.43 MiB | ✅ | `bench/RESULTS.md` |
| CRUD/lista local 10k | < 20 ms/op | 11.19 ms/op | ✅ | `go test ./internal/query -run '^$' -bench '^BenchmarkList10k$' -benchtime=3x` |
| Cobertura authz | > 90 % | 90.9 % | ✅ | `go test ./internal/policy -cover` |
| RAM idle | < 100 MB | Sin medición publicada | Pendiente | Instrumentar `serve` en reposo. |
| SSE 1k conexiones p95 | < 250 ms | Sin medición publicada | Pendiente | Arnés de carga SSE. |
| Restore completo | < 30 min | 5.4 s | ✅ | Ensayo 2026-12-02, 127 MB de DB y 16 MB de archivos. |

```powershell
cd doketfire
go test ./internal/query -run '^$' -bench '^BenchmarkList10k$' -benchtime=3x
go test ./internal/policy -cover
cd bench
go run . -engines sqlite -records 100000 -out RESULTS.md -json RESULTS.json
```

Una fila pendiente no se infiere desde otra métrica. Debe publicarse una medición propia antes de marcarla como verificada.
