package main

import (
	"strings"
	"testing"
)

// A profile still the firmware's own is an open network: a save must turn
// the encryption on, not only set a password it would ignore.
func TestWiFiSaveAlwaysTurnsOnWPA2WPA3(t *testing.T) {
	firmware := "SSID1=MTK_CHEETAH_AP_5G\nAuthMode=OPEN\nEncrypType=NONE\nWPAPSK1=\nPMFMFPC=0\n"
	for _, band := range []mtkBand{mtkBand24G, mtkBand5G} {
		got := updateMtkDatContent(firmware, buildMtkDatUpdates("Roobuck-FB011C", "Kx7mPq2vR9tz", "0", "40", 100, band))
		for _, want := range []string{"AuthMode=WPA2PSKWPA3PSK", "EncrypType=AES", "PMFMFPC=1", "WPAPSK1=Kx7mPq2vR9tz"} {
			if !strings.Contains(got, want+"\n") {
				t.Errorf("band %v: %q missing from\n%s", band, want, got)
			}
		}
	}
}
