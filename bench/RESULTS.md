# Gate 0 benchmark — Bbolt vs modernc SQLite

> Generado el 2026-12-02T18:44:14Z por `bench` (Doketfire).

## Entorno

| Campo | Valor |
|---|---|
| Go | `go1.27.3` |
| OS/arch | `windows/amd64` |
| CPU | Intel(R) Core(TM) 3 N355 (8 hilos) |
| RAM total | 15.68 GiB |

## Dataset y configuración

| Parámetro | Valor |
|---|---:|
| Registros | 100000 |
| Seed determinista | 42 |
| Batch de escritura | 1000 |
| Point reads | 2000 |
| Listas | 500 |
| Counts | 50 |
| Updates | 500 |
| Warmup por workload | 50 |

## Resultados por motor

### bbolt

- Apertura: 10.73 ms
- Seed: 100000 filas en 2021.2 ms (49476 filas/s)

| Workload | n | p50 | p95 | p99 | ops/s |
|---|---:|---:|---:|---:|---:|
| point_get | 2000 | 0.006 ms | 0.009 ms | 0.016 ms | 143513 |
| list_published | 500 | 0.060 ms | 0.099 ms | 0.160 ms | 15611 |
| count_published | 50 | 2.042 ms | 3.555 ms | 4.726 ms | 441.6 |
| update_title | 500 | 0.799 ms | 1.483 ms | 1.897 ms | 1107 |

### sqlite

- Apertura: 6.687 ms
- Seed: 100000 filas en 5681.7 ms (17600 filas/s)

| Workload | n | p50 | p95 | p99 | ops/s |
|---|---:|---:|---:|---:|---:|
| point_get | 2000 | 0.059 ms | 0.086 ms | 0.139 ms | 15859 |
| list_published | 500 | 0.166 ms | 0.228 ms | 0.349 ms | 5761 |
| count_published | 50 | 3.533 ms | 4.936 ms | 6.586 ms | 272.2 |
| update_title | 500 | 0.069 ms | 0.105 ms | 0.161 ms | 13502 |

## Comparación directa

Δ = variación porcentual del motor secundario frente al primero. En latencia, negativo es mejor; en filas/s, positivo es mejor.

| Workload | bbolt p50 | sqlite p50 | Δ p50 | bbolt p95 | sqlite p95 | Δ p95 |
|---|---:|---:|---:|---:|---:|---:|
| point_get | 0.006 ms | 0.059 ms | +863.9% | 0.009 ms | 0.086 ms | +840.7% |
| list_published | 0.060 ms | 0.166 ms | +175.1% | 0.099 ms | 0.228 ms | +131.4% |
| count_published | 2.042 ms | 3.533 ms | +73.0% | 3.555 ms | 4.936 ms | +38.8% |
| update_title | 0.799 ms | 0.069 ms | -91.4% | 1.483 ms | 0.105 ms | -92.9% |
| seed (filas/s) | 49476 | 17600 | -64.4% | — | — | — |

## Lectura rápida

- **Point reads** (p95): gana **bbolt**, 9.4× más rápido (0.009 ms vs 0.086 ms).
- **Listas indexadas** (p95): gana **bbolt**, 2.3× más rápido (0.099 ms vs 0.228 ms).
- **Counts** (p95): gana **bbolt**, 1.4× más rápido (3.555 ms vs 4.936 ms).
- **Updates** (p95): gana **sqlite**, 14.2× más rápido (0.105 ms vs 1.483 ms).
- **Seed**: gana **bbolt**, 2.8× más rápido (49476 vs 17600 filas/s).
- **Disco**: gana **sqlite**, 4.3× menos espacio (59.10 MiB vs 256.00 MiB).
- **Binario**: el build mínimo con SQLite añade 5.99 MiB frente a Bbolt (9.43 MiB vs 3.44 MiB).
- **Criterio Gate 0**: p95 de `list_published` con 100000 filas = 0.228 ms (< 50 ms) → ✅ cumple.

## Recursos

| Motor | HeapAlloc | HeapSys | Sys | RSS | DB en disco |
|---|---:|---:|---:|---:|---:|
| bbolt | 1001.93 KiB | 115.81 MiB | 124.09 MiB | 164.47 MiB | 256.00 MiB |
| sqlite | 636.55 KiB | 100.16 MiB | 110.96 MiB | 120.21 MiB | 59.10 MiB |

## Presupuestos de release v1.0

| Métrica | Presupuesto | Medición publicada | Estado |
|---|---:|---:|---|
| p95 lista indexada 100k (bbolt) | < 50 ms | 0.099 ms | ✅ |
| p95 lista indexada 100k (sqlite) | < 50 ms | 0.228 ms | ✅ |
| Binario SQLite aislado | < 50 MB | 9.43 MiB | ✅ |
| CRUD/lista local 10k | < 20 ms/op | `BenchmarkList10k`: 4.313–6.721 ms/op (3 runs) | ✅ |
| RAM idle | < 100 MB | No instrumentada por este arnés | pendiente |
| SSE 1k conexiones p95 | < 250 ms | Cubierto por test de carga, sin latencia publicada | pendiente |
| Cobertura authz | > 90 % | 93,4 % en `internal/policy` | ✅ |
| Restore completo | < 30 min | Cubierto por test funcional | pendiente de medir |

## Tamaño de binario (dependencia aislada)

Programas mínimos que solo importan el motor, compilados con `CGO_ENABLED=0` y `-trimpath`.

| Build | Tamaño |
|---|---:|
| bbolt-only | 3.44 MiB |
| sqlite-only | 9.43 MiB |

## Entradas para el go/no-go

Criterio de abandono de Gate 0: p95 de listas indexadas con 100k filas < 50 ms.

| Motor | p95 `list_published` | Cumple |
|---|---:|---|
| bbolt | 0.099 ms | ✅ |
| sqlite | 0.228 ms | ✅ |

## Notas metodológicas

- Cada motor se ejecuta en un proceso hijo separado para que la memoria de uno no contamine al otro.
- Bbolt guarda documentos JSON y mantiene índices secundarios; SQLite usa columnas, `STRICT`, WAL y `synchronous=NORMAL`.
- Bbolt confirma una transacción por lote; SQLite usa `_txlock=immediate` y una transacción por lote.
- El tamaño en disco de SQLite incluye `-wal` y `-shm` en el momento de la medición; Bbolt solo el archivo `.db`.
- No se midió CGO SQLite: requiere un toolchain C/C++ que este entorno no tiene. Queda como referencia pendiente para Gate 0.
- Una sola ejecución por motor: la varianza entre runs puede ser alta. Para cerrar Gate 0, repetir al menos 3 veces y usar la mediana.
- Las duraciones de cross-compile dependen del estado de la caché de Go; no son un benchmark de compilación en frío.
- Los números dependen del hardware, del sistema de archivos y de la caché; se publican para comparar motores, no como promesa absoluta.
