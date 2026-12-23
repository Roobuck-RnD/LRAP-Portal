package main

import (
	"strings"
	"testing"
	"time"
)

func TestStaticLeaseValidateAssignment(t *testing.T) {
	existing := []StaticLeaseConfig{
		{MAC: "AA:BB:CC:DD:EE:01", IPAddr: "10.10.18.20"},
	}

	tests := []struct {
		name    string
		mac     string
		ip      string
		netmask string
		wantErr string
	}{
		{
			name: "first address after the reserved ones",
			mac:  "AA:BB:CC:DD:EE:02",
			ip:   "10.10.18.6",
		},
		{
			name:    "antenna protected pool",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.5",
			wantErr: "must be between 10.10.18.6 and 10.10.19.254",
		},
		{
			name:    "router address",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.1",
			wantErr: "must be between",
		},
		{
			name: "dynamic pool address",
			mac:  "AA:BB:CC:DD:EE:02",
			ip:   "10.10.18.150",
		},
		{
			name: "upper half of a /23",
			mac:  "AA:BB:CC:DD:EE:02",
			ip:   "10.10.19.20",
		},
		{
			name:    "network address",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.0",
			wantErr: "outside the current LAN subnet",
		},
		{
			name:    "broadcast address",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.19.255",
			wantErr: "outside the current LAN subnet",
		},
		{
			name:    "outside the subnet",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.20.20",
			wantErr: "outside the current LAN subnet",
		},
		{
			name:    "outside a /24",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.19.20",
			netmask: "255.255.255.0",
			wantErr: "outside the current LAN subnet",
		},
		{
			name:    "top of a /24",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.254",
			netmask: "255.255.255.0",
		},
		{
			name:    "range named for a /24",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.3",
			netmask: "255.255.255.0",
			wantErr: "must be between 10.10.18.6 and 10.10.18.254",
		},
		{
			name:    "duplicate address",
			mac:     "AA:BB:CC:DD:EE:02",
			ip:      "10.10.18.20",
			wantErr: "already assigned",
		},
		{
			name: "same device may update existing assignment",
			mac:  "aa-bb-cc-dd-ee-01",
			ip:   "10.10.18.20",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			netmask := tt.netmask
			if netmask == "" {
				netmask = "255.255.254.0"
			}
			err := staticLeaseValidateAssignment(
				existing,
				tt.mac,
				tt.ip,
				"10.10.18.1",
				netmask,
			)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("staticLeaseValidateAssignment() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("staticLeaseValidateAssignment() error = %v, want containing %q", err, tt.wantErr)
			}
			if got := staticLeaseErrorStatus(err); got != 400 {
				t.Fatalf("staticLeaseErrorStatus() = %d, want 400", got)
			}
		})
	}
}

func TestStaticLeaseLeasedTo(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	leases := strings.Join([]string{
		"1800003600 aa:bb:cc:dd:ee:01 10.10.18.150 phone *",
		"1799990000 aa:bb:cc:dd:ee:02 10.10.18.151 gone *",
		"0 aa:bb:cc:dd:ee:03 10.10.18.152 forever *",
		"garbage",
	}, "\n")

	tests := []struct {
		name, ip, mac, want string
	}{
		{"leased to another device", "10.10.18.150", "AA:BB:CC:DD:EE:09", "AA:BB:CC:DD:EE:01"},
		{"leased to the same device", "10.10.18.150", "aa-bb-cc-dd-ee-01", ""},
		{"expired lease", "10.10.18.151", "AA:BB:CC:DD:EE:09", ""},
		{"lease that never expires", "10.10.18.152", "AA:BB:CC:DD:EE:09", "AA:BB:CC:DD:EE:03"},
		{"free address", "10.10.18.153", "AA:BB:CC:DD:EE:09", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := staticLeaseLeasedTo(leases, tt.ip, tt.mac, now); got != tt.want {
				t.Fatalf("staticLeaseLeasedTo() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStaticLeaseManagedAntennaMACs(t *testing.T) {
	modules := []ManagedModule{
		{
			ModuleID:  "antenna:1",
			Type:      "ap",
			Port:      "lan1",
			PortIndex: 1,
			IP:        "10.10.18.2",
			MAC:       "AA:BB:CC:DD:EE:01",
		},
	}
	leasesRaw := strings.Join([]string{
		"0 aa:bb:cc:dd:ee:02 10.10.18.3 * *",
		"0 aa:bb:cc:dd:ee:03 10.10.18.100 client *",
		"0 aa:bb:cc:dd:ee:04 10.10.18.4 * *",
	}, "\n")
	portByMAC := map[string]string{
		"AA:BB:CC:DD:EE:02": "lan2",
		"AA:BB:CC:DD:EE:03": "lan3",
	}

	got := staticLeaseManagedAntennaMACs(modules, leasesRaw, portByMAC)
	for _, mac := range []string{"AA:BB:CC:DD:EE:01", "AA:BB:CC:DD:EE:02"} {
		if _, ok := got[mac]; !ok {
			t.Fatalf("managed MAC %s was not protected", mac)
		}
	}
	for _, mac := range []string{"AA:BB:CC:DD:EE:03", "AA:BB:CC:DD:EE:04"} {
		if _, ok := got[mac]; ok {
			t.Fatalf("ordinary or unproven MAC %s was unexpectedly protected", mac)
		}
	}
}
