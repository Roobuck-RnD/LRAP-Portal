package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Factory WiFi: a chassis out of the box, or out of a factory reset, offers
// one network on the main module and every antenna module alike --
// "Roobuck-" and the last six hex digits of the main module's ra0 MAC (the
// same digits as its serial number), "_5G" added on 5 GHz, with the unit's own
// initial password. The factory sets that at manufacturing in
// factoryWiFiUnitPasswordFile (under /etc/lrap-keel, kept through resets) and
// sends it to the customer with the claim code; a unit made before has none and
// keeps the old shared 12345678.
//
// It is applied once, by the portal, when the WiFi is still the firmware's own
// and nothing says it was ever set. A marker in /etc/wireless records that it
// was: /etc/wireless is in the firmware's sysupgrade keep list, so the marker
// and the WiFi profiles it guards survive an upgrade that keeps settings
// together, and a factory reset (or an upgrade that does not keep settings)
// clears them together. So a customer's own names and password survive
// reboots and upgrades, and a reset brings the factory WiFi back.
//
// A unit already configured before this existed -- its WiFi no longer the
// firmware's -- is left as it is and only marked.

const (
	factoryWiFiPassword   = "12345678"
	factoryWiFiPrefix     = "Roobuck-"
	factoryWiFiAlreadySet = "WiFi already set on this unit"
)

var (
	factoryWiFiUnitPasswordFile = "/etc/lrap-keel/initial/wifi-password"
	factoryWiFiMarker           = "/etc/wireless/lrap-wifi-defaults.json"
	factoryWiFiROM              = "/rom"
	factoryWiFiProfiles         = []struct {
		Path string
		Band mtkBand
	}{{Mtk24GPath, mtkBand24G}, {Mtk5GPath, mtkBand5G}}
	factoryWiFiMAC = func() (string, error) {
		raw, err := os.ReadFile("/sys/class/net/ra0/address")
		return strings.TrimSpace(string(raw)), err
	}
	// How long to let the antenna modules come up and settle onto the
	// management network before writing to them: at least factoryWiFiMinWait
	// after start, then until the set of reachable modules has not changed for
	// factoryWiFiSteady, but never longer than factoryWiFiMaxWait. An antenna
	// still untagged is moved across by the adoption scan, which runs once a
	// minute, so two can arrive more than a scan apart; the steady window
	// spans two and a half scans.
	factoryWiFiMinWait = 3 * time.Minute
	factoryWiFiSteady  = 150 * time.Second
	factoryWiFiMaxWait = 10 * time.Minute
	factoryWiFiPoll    = 15 * time.Second
	factoryWiFiSleep   = time.Sleep
	factoryWiFiNow     = time.Now
	factoryWiFiRead    = getMtkWifiLogic
	factoryWiFiSave    = func(req MtkWifiInfo) error {
		_, plan, err := setMtkWifiLogic(req)
		if err != nil {
			return err
		}
		scheduleMtkWifiApply(plan)
		return nil
	}
)

type factoryWiFiRecord struct {
	Result  string   `json:"result"` // "applied" or "kept"
	SSID24  string   `json:"ssid_2g,omitempty"`
	SSID5   string   `json:"ssid_5g,omitempty"`
	Modules []string `json:"modules,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	// Applied with the unit's own initial password, not the shared one.
	UnitPassword bool   `json:"unit_password,omitempty"`
	RecordedAt   string `json:"recorded_at"`
}

// factoryWiFiPasswordForUnit is the password the factory WiFi gets: the
// unit's own if the factory set one, else the shared default.
func factoryWiFiPasswordForUnit() (string, bool) {
	raw, err := os.ReadFile(factoryWiFiUnitPasswordFile)
	if err != nil {
		return factoryWiFiPassword, false
	}
	p := strings.TrimSpace(string(raw))
	if len(p) < 8 || len(p) > 63 {
		return factoryWiFiPassword, false
	}
	for _, r := range p {
		if r < 0x21 || r > 0x7e {
			return factoryWiFiPassword, false
		}
	}
	return p, true
}

// factoryWiFiPasswordUpgradePending: the factory WiFi went on with the
// shared password -- the portal got there before the factory set the unit's
// own, which happens on the line -- and nobody has changed it since: the same
// names, still 12345678. Then the unit's own password replaces it, keeping the
// names. Checked at every start, so a unit switched off too soon gets it at
// its next.
func factoryWiFiPasswordUpgradePending() (bool, string, string) {
	if _, own := factoryWiFiPasswordForUnit(); !own {
		return false, "", ""
	}
	raw, err := os.ReadFile(factoryWiFiMarker)
	if err != nil {
		return false, "", ""
	}
	var r factoryWiFiRecord
	if json.Unmarshal(raw, &r) != nil || r.Result != "applied" || r.UnitPassword || r.SSID24 == "" || r.SSID5 == "" {
		return false, "", ""
	}
	want := map[mtkBand]string{mtkBand24G: r.SSID24, mtkBand5G: r.SSID5}
	for _, p := range factoryWiFiProfiles {
		live, err := os.ReadFile(p.Path)
		if err != nil {
			return false, "", ""
		}
		cfg := parseMtkDatContent(string(live), p.Band)
		if cfg.SSID != want[p.Band] || cfg.Pass != factoryWiFiPassword {
			return false, "", ""
		}
	}
	return true, r.SSID24, r.SSID5
}

// factoryWiFiNames is the factory SSID pair for a ra0 MAC.
func factoryWiFiNames(mac string) (string, string, error) {
	hex := strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(strings.TrimSpace(mac)))
	if len(hex) != 12 || strings.Trim(hex, "0123456789ABCDEF") != "" {
		return "", "", fmt.Errorf("not a MAC address: %q", mac)
	}
	base := factoryWiFiPrefix + hex[6:]
	return base, base + "_5G", nil
}

// factoryWiFiPending says whether the factory WiFi is still to be applied: no
// marker, and both main-module profiles still name the network the firmware
// gave them -- its own copies in /rom, or the per-unit names its first-boot
// script sets before the network starts (factoryWiFiFirstBootSSIDs). Anything
// it cannot read counts as "not pending", so a doubt never overwrites
// someone's WiFi.
func factoryWiFiPending() (bool, string) {
	if _, err := os.Stat(factoryWiFiMarker); err == nil {
		return false, "already recorded"
	}
	for _, p := range factoryWiFiProfiles {
		live, err := os.ReadFile(p.Path)
		if err != nil {
			return false, "cannot read " + p.Path
		}
		rom, err := os.ReadFile(filepath.Join(factoryWiFiROM, p.Path))
		if err != nil {
			return false, "no firmware copy of " + p.Path
		}
		ssid := parseMtkDatContent(string(live), p.Band).SSID
		if ssid != parseMtkDatContent(string(rom), p.Band).SSID && !factoryWiFiFirstBootSSIDs(p.Band)[ssid] {
			return false, factoryWiFiAlreadySet
		}
	}
	return true, ""
}

// factoryWiFiFirstBootSSIDs are the names the firmware's first boot gives a
// main module's radios (/etc/uci-defaults/99-lrap-wifi-init, before that
// /sbin/boot_times.sh): a prefix and get_wifi_mac, the last six hex digits of
// ra0's MAC -- the digits factoryWiFiNames uses too. Without them a unit that
// had just been through its first boot looked as if someone had set its WiFi,
// and kept the first-boot names and the shared password.
func factoryWiFiFirstBootSSIDs(band mtkBand) map[string]bool {
	mac, err := factoryWiFiMAC()
	if err != nil {
		return nil
	}
	hex := strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(strings.TrimSpace(mac)))
	if len(hex) != 12 {
		return nil
	}
	tail := hex[6:]
	if band == mtkBand5G {
		return map[string]bool{"RoobuckAC5.8_" + tail: true, "MT7981_5.8_" + tail: true}
	}
	return map[string]bool{"RoobuckAC2.4_" + tail: true, "MT7981_2.4_" + tail: true}
}

func recordFactoryWiFi(r factoryWiFiRecord) {
	r.RecordedAt = factoryWiFiNow().UTC().Format(time.RFC3339)
	raw, _ := json.MarshalIndent(r, "", "  ")
	tmp := factoryWiFiMarker + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		log.Printf("[WiFi defaults] cannot record: %v", err)
		return
	}
	if err := os.Rename(tmp, factoryWiFiMarker); err != nil {
		log.Printf("[WiFi defaults] cannot record: %v", err)
	}
}

// reachableModules is what a save would write to now: the main module and
// every antenna that answered with its identity known.
func reachableModules(info MtkWifiInfo) []MtkWifiModuleRadio {
	var out []MtkWifiModuleRadio
	for _, m := range info.Modules {
		if m.Type == "main" || (m.Online && m.IdentityReady && m.ModuleID != "") {
			out = append(out, m)
		}
	}
	return out
}

func moduleKey(mods []MtkWifiModuleRadio) string {
	ids := make([]string, 0, len(mods))
	for _, m := range mods {
		ids = append(ids, m.ModuleID)
	}
	return strings.Join(ids, ",")
}

// applyFactoryWiFiDefaults runs once at startup, in the background.
func applyFactoryWiFiDefaults() {
	pending, why := factoryWiFiPending()
	upgrade, ssid24, ssid5 := false, "", ""
	if !pending {
		if upgrade, ssid24, ssid5 = factoryWiFiPasswordUpgradePending(); !upgrade {
			if why == factoryWiFiAlreadySet {
				recordFactoryWiFi(factoryWiFiRecord{Result: "kept", Reason: why})
			}
			return
		}
	}
	if !upgrade {
		mac, err := factoryWiFiMAC()
		if err != nil {
			log.Printf("[WiFi defaults] no ra0 address, not applied: %v", err)
			return
		}
		if ssid24, ssid5, err = factoryWiFiNames(mac); err != nil {
			log.Printf("[WiFi defaults] not applied: %v", err)
			return
		}
	}
	password, own := factoryWiFiPasswordForUnit()

	start := factoryWiFiNow()
	var info MtkWifiInfo
	lastKey, lastChange := "", start
	for {
		if easyMeshOwnsWiFi() {
			log.Printf("[WiFi defaults] a Mesh owns the WiFi; not applied")
			return
		}
		current, err := factoryWiFiRead()
		if err == nil {
			info = current
			if key := moduleKey(reachableModules(info)); key != lastKey {
				lastKey, lastChange = key, factoryWiFiNow()
			}
		}
		now := factoryWiFiNow()
		if now.Sub(start) >= factoryWiFiMaxWait ||
			(now.Sub(start) >= factoryWiFiMinWait && now.Sub(lastChange) >= factoryWiFiSteady && lastKey != "") {
			break
		}
		factoryWiFiSleep(factoryWiFiPoll)
	}
	mods := reachableModules(info)
	if len(mods) == 0 {
		log.Printf("[WiFi defaults] the WiFi configuration could not be read; not applied")
		return
	}
	// Someone may have saved their own WiFi while this waited.
	if upgrade {
		if still, _, _ := factoryWiFiPasswordUpgradePending(); !still {
			return
		}
	} else if pending, _ := factoryWiFiPending(); !pending {
		recordFactoryWiFi(factoryWiFiRecord{Result: "kept", Reason: "WiFi set while waiting"})
		return
	}

	req := info
	req.SSID24, req.Pass24 = ssid24, password
	req.SSID5, req.Pass5 = ssid5, password
	req.Modules = mods
	if err := factoryWiFiSave(req); err != nil {
		// No marker: the next start tries again.
		log.Printf("[WiFi defaults] not applied: %v", err)
		return
	}
	names := make([]string, 0, len(mods))
	for _, m := range mods {
		names = append(names, nonEmpty(m.Name, m.ModuleID))
	}
	recordFactoryWiFi(factoryWiFiRecord{Result: "applied", SSID24: ssid24, SSID5: ssid5, Modules: names, UnitPassword: own})
	log.Printf("[WiFi defaults] %s / %s on %d module(s), the unit's own password: %v", ssid24, ssid5, len(mods), own)
}
