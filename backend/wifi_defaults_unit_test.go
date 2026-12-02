package main

import (
	"os"
	"path/filepath"
	"testing"
)

func unitPassword(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(factoryWiFiUnitPasswordFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(factoryWiFiUnitPasswordFile, []byte(p+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A unit made with its own initial password offers it, not the shared one.
func TestFactoryWiFiUsesTheUnitsOwnPassword(t *testing.T) {
	factoryUnit(t, "RoobuckAC2.4_F5EB7C", "MTK_CHEETAH_AP_5G")
	unitPassword(t, "Kx7mPq2vR9tz")
	factoryWiFiRead = func() (MtkWifiInfo, error) { return chassis(), nil }
	var saved *MtkWifiInfo
	factoryWiFiSave = func(req MtkWifiInfo) error { saved = &req; return nil }

	applyFactoryWiFiDefaults()

	if saved == nil || saved.Pass24 != "Kx7mPq2vR9tz" || saved.Pass5 != "Kx7mPq2vR9tz" || saved.SSID24 != "Roobuck-FB00A4" {
		t.Fatalf("saved %+v", saved)
	}
	if r := recorded(t); r.Result != "applied" || !r.UnitPassword {
		t.Errorf("recorded %+v", r)
	}
}

// The portal put the factory WiFi on with the shared password before the
// factory set the unit's own: at the next start the unit's own replaces it,
// the names staying as they are.
func TestFactoryWiFiReplacesTheSharedPasswordWithTheUnitsOwn(t *testing.T) {
	factoryUnit(t, "Roobuck-FB00A4", "Roobuck-FB00A4_5G")
	recordFactoryWiFi(factoryWiFiRecord{Result: "applied", SSID24: "Roobuck-FB00A4", SSID5: "Roobuck-FB00A4_5G"})
	unitPassword(t, "Kx7mPq2vR9tz")
	factoryWiFiRead = func() (MtkWifiInfo, error) { return chassis(), nil }
	var saved *MtkWifiInfo
	factoryWiFiSave = func(req MtkWifiInfo) error { saved = &req; return nil }

	applyFactoryWiFiDefaults()

	if saved == nil || saved.SSID24 != "Roobuck-FB00A4" || saved.SSID5 != "Roobuck-FB00A4_5G" || saved.Pass24 != "Kx7mPq2vR9tz" {
		t.Fatalf("saved %+v", saved)
	}
	if r := recorded(t); !r.UnitPassword {
		t.Errorf("recorded %+v", r)
	}
}

// A customer who changed the password, or the names, keeps them.
func TestFactoryWiFiLeavesAChangedWiFiAlone(t *testing.T) {
	for _, tc := range []struct{ name, ssid string }{{"names changed", "Site-Office"}, {"names kept", "Roobuck-FB00A4"}} {
		t.Run(tc.name, func(t *testing.T) {
			factoryUnit(t, tc.ssid, tc.ssid+"_5G")
			if tc.name == "names kept" {
				// Same names, own password.
				for _, p := range factoryWiFiProfiles {
					if err := os.WriteFile(p.Path, []byte("SSID1="+tc.ssid+map[mtkBand]string{mtkBand24G: "", mtkBand5G: "_5G"}[p.Band]+"\nWPAPSK1=theirs-now\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			recordFactoryWiFi(factoryWiFiRecord{Result: "applied", SSID24: "Roobuck-FB00A4", SSID5: "Roobuck-FB00A4_5G"})
			unitPassword(t, "Kx7mPq2vR9tz")
			factoryWiFiSave = func(MtkWifiInfo) error { t.Fatal("overwrote the WiFi"); return nil }

			applyFactoryWiFiDefaults()
		})
	}
}

// Anything that is not a usable WPA password falls back to the shared one.
func TestFactoryWiFiIgnoresABadUnitPassword(t *testing.T) {
	factoryUnit(t, "RoobuckAC2.4_F5EB7C", "MTK_CHEETAH_AP_5G")
	for _, bad := range []string{"short", "has space in it", "éééééééé"} {
		unitPassword(t, bad)
		if p, own := factoryWiFiPasswordForUnit(); own || p != factoryWiFiPassword {
			t.Errorf("%q: got %q, own=%v", bad, p, own)
		}
	}
}

// The firmware's first boot names the radios after the unit before the portal
// starts; that is still the factory WiFi, not someone's.
func TestFactoryWiFiAppliedAfterTheFirstBootNamedTheRadios(t *testing.T) {
	factoryUnit(t, "RoobuckAC2.4_FB00A4", "RoobuckAC5.8_FB00A4")
	unitPassword(t, "Kx7mPq2vR9tz")
	factoryWiFiRead = func() (MtkWifiInfo, error) { return chassis(), nil }
	var saved *MtkWifiInfo
	factoryWiFiSave = func(req MtkWifiInfo) error { saved = &req; return nil }

	applyFactoryWiFiDefaults()

	if saved == nil || saved.SSID24 != "Roobuck-FB00A4" || saved.SSID5 != "Roobuck-FB00A4_5G" || saved.Pass24 != "Kx7mPq2vR9tz" {
		t.Fatalf("saved %+v", saved)
	}
}

// Another unit's first-boot names are someone's WiFi here.
func TestFactoryWiFiKeepsAnotherUnitsFirstBootNames(t *testing.T) {
	factoryUnit(t, "RoobuckAC2.4_123456", "RoobuckAC5.8_123456")
	factoryWiFiSave = func(MtkWifiInfo) error { t.Fatal("overwrote the WiFi"); return nil }
	applyFactoryWiFiDefaults()
	if r := recorded(t); r.Result != "kept" {
		t.Errorf("recorded %+v", r)
	}
}
