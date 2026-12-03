package main

import (
	"fmt"
	"runtime"
	"strings"
	"time"
)

type Env struct {
	GeneratedAt   string `json:"generated_at"`
	GoVersion     string `json:"go_version"`
	GOOS          string `json:"goos"`
	GOARCH        string `json:"goarch"`
	NumCPU        int    `json:"num_cpu"`
	CPUModel      string `json:"cpu_model"`
	TotalRAMBytes uint64 `json:"total_ram_bytes"`
}

type Report struct {
	Environment  Env                  `json:"environment"`
	Config       Config               `json:"config"`
	Results      []EngineResult       `json:"results"`
	BinarySizes  []BinarySize         `json:"binary_sizes,omitempty"`
	CrossCompile []CrossCompileResult `json:"cross_compile,omitempty"`
}

func collectEnv() Env {
	return Env{
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		GoVersion:     runtime.Version(),
		GOOS:          runtime.GOOS,
		GOARCH:        runtime.GOARCH,
		NumCPU:        runtime.NumCPU(),
		CPUModel:      cpuModel(),
		TotalRAMBytes: totalRAM(),
	}
}

func (r Report) Markdown() string {
	var b strings.Builder
	b.WriteString("# Benchmark SQLite — Doketfire\n\n")
	fmt.Fprintf(&b, "> Generado el %s por `bench`.\n\n", r.Environment.GeneratedAt)

	b.WriteString("## Entorno\n\n| Campo | Valor |\n|---|---|\n")
	fmt.Fprintf(&b, "| Go | `%s` |\n", r.Environment.GoVersion)
	fmt.Fprintf(&b, "| OS/arch | `%s/%s` |\n", r.Environment.GOOS, r.Environment.GOARCH)
	fmt.Fprintf(&b, "| CPU | %s (%d hilos) |\n", r.Environment.CPUModel, r.Environment.NumCPU)
	fmt.Fprintf(&b, "| RAM total | %s |\n\n", formatBytes(r.Environment.TotalRAMBytes))

	b.WriteString("## Dataset y configuración\n\n| Parámetro | Valor |\n|---|---:|\n")
	fmt.Fprintf(&b, "| Registros | %d |\n", r.Config.Records)
	fmt.Fprintf(&b, "| Seed determinista | %d |\n", r.Config.Seed)
	fmt.Fprintf(&b, "| Batch de escritura | %d |\n", r.Config.Batch)
	fmt.Fprintf(&b, "| Point reads | %d |\n", r.Config.PointReads)
	fmt.Fprintf(&b, "| Listas | %d |\n", r.Config.Lists)
	fmt.Fprintf(&b, "| Counts | %d |\n", r.Config.Counts)
	fmt.Fprintf(&b, "| Updates | %d |\n", r.Config.Updates)
	fmt.Fprintf(&b, "| Warmup por workload | %d |\n\n", r.Config.Warmup)

	b.WriteString("## Resultados\n\n")
	for _, res := range r.Results {
		fmt.Fprintf(&b, "### %s\n\n", res.Engine)
		fmt.Fprintf(&b, "- Apertura: %s\n", formatMS(res.OpenMS))
		fmt.Fprintf(&b, "- Seed: %d filas en %s (%s filas/s)\n\n", res.Records, formatMS(res.SeedMS), formatRate(res.SeedRowsPerSec))
		b.WriteString("| Workload | n | p50 | p95 | p99 | ops/s |\n|---|---:|---:|---:|---:|---:|\n")
		for _, s := range res.Workloads {
			fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s |\n", s.Name, s.N, formatMS(s.P50MS), formatMS(s.P95MS), formatMS(s.P99MS), formatRate(s.OpsPerSec))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Recursos\n\n| Motor | HeapAlloc | HeapSys | Sys | RSS | DB en disco |\n|---|---:|---:|---:|---:|---:|\n")
	for _, res := range r.Results {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", res.Engine, formatBytes(res.HeapAllocBytes), formatBytes(res.HeapSysBytes), formatBytes(res.SysBytes), formatBytes(res.RSSBytes), formatBytes(uint64(res.DiskBytes)))
	}
	b.WriteString("\n")

	b.WriteString("## Presupuestos medidos\n\n| Métrica | Presupuesto | Medición | Estado |\n|---|---:|---:|---|\n")
	for _, res := range r.Results {
		for _, s := range res.Workloads {
			if s.Name == "list_published" {
				status := "❌"
				if s.P95MS < 50 {
					status = "✅"
				}
				fmt.Fprintf(&b, "| p95 lista indexada %d | < 50 ms | %s | %s |\n", r.Config.Records, formatMS(s.P95MS), status)
			}
		}
	}
	for _, size := range r.BinarySizes {
		if size.Name == "sqlite-only" {
			status := "❌"
			if size.Bytes < 50*1024*1024 {
				status = "✅"
			}
			fmt.Fprintf(&b, "| Binario SQLite aislado | < 50 MB | %s | %s |\n", formatBytes(uint64(size.Bytes)), status)
		}
	}
	b.WriteString("\nLos presupuestos que este arnés no mide se mantienen en `BUDGETS.md`.\n\n")

	if len(r.BinarySizes) > 0 {
		b.WriteString("## Tamaño de binario\n\n| Build | Tamaño |\n|---|---:|\n")
		for _, s := range r.BinarySizes {
			fmt.Fprintf(&b, "| %s | %s |\n", s.Name, formatBytes(uint64(s.Bytes)))
		}
		b.WriteString("\n")
	}
	if len(r.CrossCompile) > 0 {
		b.WriteString("## Cross-compile (`CGO_ENABLED=0`)\n\n| Target | Resultado | Duración | Binario |\n|---|---|---:|---:|\n")
		for _, c := range r.CrossCompile {
			status := "✅"
			if !c.OK {
				status = "❌ " + c.Error
			}
			fmt.Fprintf(&b, "| %s/%s | %s | %s | %s |\n", c.GOOS, c.GOARCH, status, formatMS(c.DurationMS), formatBytes(uint64(c.Bytes)))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Notas metodológicas\n\n")
	b.WriteString("- SQLite se ejecuta en un proceso hijo para aislar la medición de memoria.\n")
	b.WriteString("- La base usa columnas, `STRICT`, WAL y `synchronous=NORMAL`.\n")
	b.WriteString("- El tamaño de SQLite incluye `-wal` y `-shm` durante la medición.\n")
	b.WriteString("- Repetir al menos tres veces y usar la mediana al evaluar una regresión.\n")
	b.WriteString("- Los números dependen de hardware, sistema de archivos y caché; no son una promesa de rendimiento.\n")
	return b.String()
}

func formatMS(v float64) string {
	switch {
	case v >= 100:
		return fmt.Sprintf("%.1f ms", v)
	case v >= 10:
		return fmt.Sprintf("%.2f ms", v)
	default:
		return fmt.Sprintf("%.3f ms", v)
	}
}

func formatRate(v float64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

func formatBytes(v uint64) string {
	const unit = 1024
	if v < unit {
		return fmt.Sprintf("%d B", v)
	}
	div, exp := uint64(unit), 0
	for n := v / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(v)/float64(div), "KMGTPE"[exp])
}
