package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRates(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rates.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRatesFile(t *testing.T) {
	b := strings.ReplaceAll(`{"enterprise": {
		"compute_cu_hour": "0.5", "storage_gb_month": "0.35", "instant_restore_gb_month": "0.2", "snapshot_gb_month": "0.09",
		"object_storage_gb_month": "0.023", "public_transfer_gb": "0.1", "public_transfer_included_gb": "1000",
		"private_transfer_gb": "0.01", "extra_branch_month": "1.5", "included_branches": "25",
		"functions_active_capacity_hour": "0.12", "functions_waiting_capacity_hour": "0.03", "functions_million_invocations": "0.6"}}`, "\t", "")
	rates, err := LoadRates(writeRates(t, b))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rates["launch"]; !ok {
		t.Error("the built-in launch is gone")
	}
	if got := decimal(rates["enterprise"].computeCUSecond); got != "0.000138888889" {
		t.Errorf("compute of enterprise per CU-second = %s", got)
	}
}

func TestLoadRatesRejects(t *testing.T) {
	for name, body := range map[string]string{
		"a missing price":  `{"x": {"compute_cu_hour": "1"}}`,
		"an unknown field": `{"x": {"compute_cu_houre": "1"}}`,
		"not JSON":         `{`,
	} {
		if _, err := LoadRates(writeRates(t, body)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
