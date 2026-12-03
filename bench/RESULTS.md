# Resultados de benchmark SQLite

**Generado:** 2026-12-02  
**Entorno:** Windows/amd64, Go 1.27.3, Intel Core 3 N355, 15.68 GiB RAM.  
**Dataset:** 100.000 registros deterministas.

| Workload | p50 | p95 | p99 |
|---|---:|---:|---:|
| point_get | 0.059 ms | 0.086 ms | 0.139 ms |
| list_published | 0.166 ms | 0.228 ms | 0.349 ms |
| count_published | 3.533 ms | 4.936 ms | 6.586 ms |
| update_title | 0.069 ms | 0.105 ms | 0.161 ms |

- Apertura: 6.687 ms.
- Inserción: 100.000 filas en 5681.7 ms (17.600 filas/s).
- Tamaño de SQLite durante la medición: 59.10 MiB, incluyendo WAL y SHM.
- Binario SQLite aislado: 9.43 MiB.

La lista indexada cumple el presupuesto de p95 inferior a 50 ms en este entorno. Estas mediciones son puntuales y no constituyen una promesa de rendimiento. Reproducir con el comando de [README.md](README.md) al cambiar el camino de consulta.
