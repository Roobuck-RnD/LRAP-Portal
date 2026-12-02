package main

// One network on the main module and every antenna module alike: the portal
// writes the same names and password to all of them when someone saves the
// WiFi, and when it puts the factory WiFi on. A module that missed that -- one
// factory reset on its own, or a replacement -- comes up with its firmware's
// first-boot WiFi instead: a name of its own and the shared password 12345678,
// because the unit's own WiFi password is kept on the main module only. So once
// a minute every reachable module is compared with the main module, and one
// whose names or password differ is given the main module's (its own channel,
// width and power stay as they are).
//
// Not while a save is being applied, while a Mesh owns the WiFi, or while the
// main module's own factory WiFi is still to be applied: that writes every
// module itself.

import (
	"log"
	"time"
)

var (
	moduleWiFiSyncStart    = 3 * time.Minute
	moduleWiFiSyncInterval = time.Minute

	moduleWiFiSyncRead         = getMtkWifiLogic
	moduleWiFiSyncReadModule   = readRemoteMtkWifiCredentials
	moduleWiFiSyncWrite        = updateRemoteMtkWifi
	moduleWiFiSyncFactoryUnset = func() bool { pending, _ := factoryWiFiPending(); return pending }
	moduleWiFiSyncMeshOwns     = easyMeshOwnsWiFi
	moduleWiFiSyncApplyPending = mtkWifiApplyPending.Load
	moduleWiFiSyncSleep        = time.Sleep
)

type mtkWifiCredentials struct {
	SSID24, Pass24, SSID5, Pass5 string
}

func readRemoteMtkWifiCredentials(ip string) (mtkWifiCredentials, error) {
	raw24, err := ubusFileReadRemote(ip, Mtk24GPath)
	if err != nil {
		return mtkWifiCredentials{}, err
	}
	raw5, err := ubusFileReadRemote(ip, Mtk5GPath)
	if err != nil {
		return mtkWifiCredentials{}, err
	}
	c24 := parseMtkDatContent(raw24, mtkBand24G)
	c5 := parseMtkDatContent(raw5, mtkBand5G)
	return mtkWifiCredentials{SSID24: c24.SSID, Pass24: c24.Pass, SSID5: c5.SSID, Pass5: c5.Pass}, nil
}

func startModuleWiFiSync() {
	go func() {
		moduleWiFiSyncSleep(moduleWiFiSyncStart)
		for {
			syncModuleWiFi()
			moduleWiFiSyncSleep(moduleWiFiSyncInterval)
		}
	}()
}

// syncModuleWiFi does one pass and returns how many modules it rewrote.
func syncModuleWiFi() int {
	if moduleWiFiSyncApplyPending() || moduleWiFiSyncMeshOwns() || moduleWiFiSyncFactoryUnset() {
		return 0
	}
	info, err := moduleWiFiSyncRead()
	if err != nil || info.SSID24 == "" || info.SSID5 == "" || len(info.Pass24) < 8 || len(info.Pass5) < 8 {
		return 0
	}
	want := mtkWifiCredentials{SSID24: info.SSID24, Pass24: info.Pass24, SSID5: info.SSID5, Pass5: info.Pass5}
	synced := 0
	for _, m := range info.Modules {
		if m.Type == "main" || !m.Online || !m.IdentityReady || m.IP == "" {
			continue
		}
		have, err := moduleWiFiSyncReadModule(m.IP)
		if err != nil || have == want {
			continue
		}
		log.Printf("[WiFi sync] %s (%s) offers %q/%q, not the chassis WiFi; giving it %q/%q",
			nonEmpty(m.Name, m.ModuleID), m.IP, have.SSID24, have.SSID5, want.SSID24, want.SSID5)
		if err := moduleWiFiSyncWrite(m.IP, info, m); err != nil {
			log.Printf("[WiFi sync] %s: %v", m.IP, err)
			continue
		}
		synced++
	}
	return synced
}
