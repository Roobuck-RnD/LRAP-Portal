package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateSSIDAndPassNeedsPassphrase(t *testing.T) {
	tests := []struct {
		pass    string
		wantErr string
	}{
		{"", "at least 8"},
		{"1234567", "at least 8"},
		{"12345678", ""},
		{strings.Repeat("a", 63), ""},
		{strings.Repeat("a", 64), "63 characters"},
	}
	for _, tt := range tests {
		err := validateSSIDAndPass("2.4g", "Roobuck-FB00A4", tt.pass)
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("pass of %d characters: error %v, want nil", len(tt.pass), err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("pass of %d characters: error %v, want containing %q", len(tt.pass), err, tt.wantErr)
		}
	}
}

func TestCcOfflineAntennaModules(t *testing.T) {
	answered := []ConnectedClientModule{{ModuleID: "antenna:1", Name: "Antenna1", Type: "ap", Online: true}}
	got := ccOfflineAntennaModules([]int{1, 3}, answered)
	if len(got) != 1 {
		t.Fatalf("got %d offline modules, want 1: %+v", len(got), got)
	}
	m := got[0]
	if m.ModuleID != "antenna:3" || m.Name != "Antenna3" || m.Type != "ap" || m.Port != "lan3" || m.Online {
		t.Fatalf("offline module = %+v", m)
	}
	if m.Clients == nil || len(m.Clients) != 0 {
		t.Fatalf("offline module clients = %#v, want an empty list", m.Clients)
	}
	if got := ccOfflineAntennaModules(nil, answered); len(got) != 0 {
		t.Fatalf("no linked ports: got %+v, want none", got)
	}
}

func TestValidateHostname(t *testing.T) {
	for _, ok := range []string{"Roobuck", "Roobuck-FB00A4", "a", "a1", strings.Repeat("a", 63)} {
		if err := validateHostname(ok); err != nil {
			t.Errorf("validateHostname(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "-lead", "trail-", "has space", "dot.name", "under_score", strings.Repeat("a", 64)} {
		if err := validateHostname(bad); err == nil {
			t.Errorf("validateHostname(%q) = nil, want an error", bad)
		}
	}
}

func TestReadLocalTemperature(t *testing.T) {
	old := thermalZonePath
	defer func() { thermalZonePath = old }()
	dir := t.TempDir()

	thermalZonePath = filepath.Join(dir, "missing")
	if got := readLocalTemperature(); got != "" {
		t.Fatalf("no thermal zone: got %q, want empty", got)
	}

	thermalZonePath = filepath.Join(dir, "temp")
	for raw, want := range map[string]string{"52300\n": "52.3 °C", "-5000": "-5.0 °C", "999999": "", "junk": ""} {
		if err := os.WriteFile(thermalZonePath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := readLocalTemperature(); got != want {
			t.Errorf("thermal zone %q: got %q, want %q", raw, got, want)
		}
	}
}
