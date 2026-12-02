package main

import (
	"errors"
	"testing"
)

func withModuleWiFiSync(t *testing.T, info MtkWifiInfo, modules map[string]mtkWifiCredentials) *[]string {
	t.Helper()
	oldRead, oldReadModule, oldWrite := moduleWiFiSyncRead, moduleWiFiSyncReadModule, moduleWiFiSyncWrite
	oldFactory, oldMesh, oldPending := moduleWiFiSyncFactoryUnset, moduleWiFiSyncMeshOwns, moduleWiFiSyncApplyPending
	t.Cleanup(func() {
		moduleWiFiSyncRead, moduleWiFiSyncReadModule, moduleWiFiSyncWrite = oldRead, oldReadModule, oldWrite
		moduleWiFiSyncFactoryUnset, moduleWiFiSyncMeshOwns, moduleWiFiSyncApplyPending = oldFactory, oldMesh, oldPending
	})
	written := []string{}
	moduleWiFiSyncRead = func() (MtkWifiInfo, error) { return info, nil }
	moduleWiFiSyncReadModule = func(ip string) (mtkWifiCredentials, error) {
		c, ok := modules[ip]
		if !ok {
			return mtkWifiCredentials{}, errors.New("unreachable")
		}
		return c, nil
	}
	moduleWiFiSyncWrite = func(ip string, req MtkWifiInfo, m MtkWifiModuleRadio) error {
		if req.SSID24 != info.SSID24 || req.Pass5 != info.Pass5 || m.IP != ip {
			t.Errorf("wrote %+v to %s (%s)", req, ip, m.IP)
		}
		written = append(written, ip)
		return nil
	}
	moduleWiFiSyncFactoryUnset = func() bool { return false }
	moduleWiFiSyncMeshOwns = func() bool { return false }
	moduleWiFiSyncApplyPending = func() bool { return false }
	return &written
}

func syncChassis() MtkWifiInfo {
	return MtkWifiInfo{SSID24: "Roobuck-FB011C", Pass24: "Kx7mPq2vR9tz", SSID5: "Roobuck-FB011C_5G", Pass5: "Kx7mPq2vR9tz",
		Modules: []MtkWifiModuleRadio{
			{ModuleID: "main", Type: "main", Online: true, IdentityReady: true},
			{ModuleID: "antenna:1", Type: "ap", IP: "172.31.255.2", Online: true, IdentityReady: true},
			{ModuleID: "antenna:3", Type: "ap", IP: "172.31.255.5", Online: true, IdentityReady: true},
			{ModuleID: "antenna:4", Type: "ap", IP: "172.31.255.6", Online: false, IdentityReady: true},
		}}
}

// A module back from its own factory reset offers its first-boot WiFi and the
// shared password; it is given the chassis WiFi, and only it.
func TestModuleWiFiSyncRewritesOnlyTheModuleThatDiffers(t *testing.T) {
	same := mtkWifiCredentials{"Roobuck-FB011C", "Kx7mPq2vR9tz", "Roobuck-FB011C_5G", "Kx7mPq2vR9tz"}
	written := withModuleWiFiSync(t, syncChassis(), map[string]mtkWifiCredentials{
		"172.31.255.2": same,
		"172.31.255.5": {"RoobuckAP2.4_FB0068", "12345678", "RoobuckAP5.8_FB0068", "12345678"},
		"172.31.255.6": {"Other", "12345678", "Other_5G", "12345678"}, // offline: left alone
	})
	if n := syncModuleWiFi(); n != 1 || len(*written) != 1 || (*written)[0] != "172.31.255.5" {
		t.Fatalf("synced %d, wrote %v", n, *written)
	}
}

// A password alone that differs is rewritten too.
func TestModuleWiFiSyncRewritesADifferentPassword(t *testing.T) {
	written := withModuleWiFiSync(t, syncChassis(), map[string]mtkWifiCredentials{
		"172.31.255.2": {"Roobuck-FB011C", "12345678", "Roobuck-FB011C_5G", "Kx7mPq2vR9tz"},
	})
	if n := syncModuleWiFi(); n != 1 || (*written)[0] != "172.31.255.2" {
		t.Fatalf("synced %d, wrote %v", n, *written)
	}
}

// Not while the factory WiFi is still to be applied, a Mesh owns the WiFi, or
// a save is being applied.
func TestModuleWiFiSyncStandsAside(t *testing.T) {
	diff := map[string]mtkWifiCredentials{"172.31.255.5": {"x", "12345678", "y", "12345678"}}
	for name, set := range map[string]func(){
		"factory":  func() { moduleWiFiSyncFactoryUnset = func() bool { return true } },
		"mesh":     func() { moduleWiFiSyncMeshOwns = func() bool { return true } },
		"applying": func() { moduleWiFiSyncApplyPending = func() bool { return true } },
	} {
		t.Run(name, func(t *testing.T) {
			written := withModuleWiFiSync(t, syncChassis(), diff)
			set()
			if n := syncModuleWiFi(); n != 0 || len(*written) != 0 {
				t.Fatalf("synced %d", n)
			}
		})
	}
}
