package main

import (
	"strings"
	"testing"
)

func TestReportBudgetSectionOnlyUsesMeasuredData(t *testing.T) {
	report := Report{
		Environment: Env{GeneratedAt: "2026-12-02T00:00:00Z", GoVersion: "go1.25"},
		Config:      Config{Records: 100000},
		Results: []EngineResult{{
			Engine: "sqlite",
			Workloads: []Stats{{
				Name:  "list_published",
				P95MS: 0.25,
			}},
		}},
		BinarySizes: []BinarySize{{Name: "sqlite-only", Bytes: 9 << 20}},
	}

	md := report.Markdown()
	for _, manualClaim := range []string{"BenchmarkList10k", "93,4", "RAM idle", "SSE 1k conexiones"} {
		if strings.Contains(md, manualClaim) {
			t.Fatalf("generated report includes manual budget claim %q", manualClaim)
		}
	}
	if !strings.Contains(md, "BUDGETS.md") {
		t.Fatal("generated report does not point to BUDGETS.md")
	}
	if !strings.Contains(md, "p95 lista indexada 100000 (sqlite)") {
		t.Fatal("generated report does not include the measured list budget row")
	}
	if !strings.Contains(md, "Binario SQLite aislado") {
		t.Fatal("generated report does not include the measured binary size row")
	}
}
