package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The mapd control plane carries only the three keys the known-good vendor
// recipe writes. BhPriority* and DhcpCtl must be left at their firmware values:
// the factory already prefers 5GHz (2G=3 Low, 5GL/5GH=1 High), and DhcpCtl is
// what lets mapd hand the Agent's client network over to the Root by itself.
// The Backhaul band is enforced by which interfaces the WPS registrar and
// enrollee are armed on, not by rewriting mapd's band priorities.
func TestEasyMeshMapdUpdatesCarryOnlyTheVendorRecipeKeys(t *testing.T) {
	for _, band := range []string{"2g", "5g"} {
		updates := easyMeshMapdUpdates("1", "2", band)
		if updates["DeviceRole"] != "2" || updates["mode"] != "1" || updates["MapMode"] != "1" {
			t.Fatalf("unexpected Agent controls for %s: %#v", band, updates)
		}
		if len(updates) != 3 {
			t.Fatalf("mapd updates for %s carry keys the vendor recipe never writes: %#v", band, updates)
		}
		for _, forbidden := range []string{"DhcpCtl", "BhPriority2G", "BhPriority5GL", "BhPriority5GH", "BhPriority6G"} {
			if _, present := updates[forbidden]; present {
				t.Fatalf("%s must be left at its firmware value: %#v", forbidden, updates)
			}
		}
	}
	if controller := easyMeshMapdUpdates("0", "1", "5g"); controller["DeviceRole"] != "1" || controller["mode"] != "0" {
		t.Fatalf("unexpected Controller controls: %#v", controller)
	}
}

func TestEasyMeshRuntimeConfigMustMatchSavedRole(t *testing.T) {
	controllerRuntime := "MapMode=1\nmode=0\nDeviceRole=1\nDhcpCtl=0\nBhPriority2G=0\nBhPriority5GL=1\nBhPriority5GH=1\nBhPriority6G=0\n"
	if !easyMeshRuntimeConfigMatches(controllerRuntime, "controller", "5g") {
		t.Fatal("valid Controller runtime configuration was rejected")
	}
	if easyMeshRuntimeConfigMatches(controllerRuntime, "agent", "5g") {
		t.Fatal("Controller runtime configuration must not satisfy an Agent role")
	}
	staleRole := strings.Replace(controllerRuntime, "DeviceRole=1", "DeviceRole=2", 1)
	if easyMeshRuntimeConfigMatches(staleRole, "controller", "5g") {
		t.Fatal("a stale device role must trigger runtime reconciliation")
	}
	// A factory image ships mapd_cfg without MapMode at all; that must count as
	// out of sync so reconciliation adds the control-plane switch.
	noMapMode := strings.Replace(controllerRuntime, "MapMode=1\n", "", 1)
	if easyMeshRuntimeConfigMatches(noMapMode, "controller", "5g") {
		t.Fatal("a mapd runtime without MapMode must trigger reconciliation")
	}
}

func TestEasyMeshTopologyDeviceIDsNormalizesALMACs(t *testing.T) {
	topology := `{"topology information":[{"AL MAC":"F0:A8:82:FB:00:A4"},{"AL MAC":" f0:a8:82:fb:00:e4 "}]}`
	devices := easyMeshTopologyDeviceIDs(topology)
	for _, alID := range []string{"f0:a8:82:fb:00:a4", "f0:a8:82:fb:00:e4"} {
		if !devices[alID] {
			t.Fatalf("topology device %s was not normalized: %#v", alID, devices)
		}
	}
	if len(easyMeshTopologyDeviceIDs("not-json")) != 0 {
		t.Fatal("invalid topology must produce an empty device set")
	}
}

func TestEasyMeshRemoteNodesJoinWirelessTopologyToDHCPLease(t *testing.T) {
	originalReachable := easyMeshManagementReachable
	originalBelongs := easyMeshLeaseBelongsToChassis
	t.Cleanup(func() {
		easyMeshManagementReachable = originalReachable
		easyMeshLeaseBelongsToChassis = originalBelongs
	})
	easyMeshManagementReachable = func(ip string) bool { return ip == "10.10.18.236" }
	// The lease is only attributed once its holder identifies itself as this
	// chassis; the downstream main module does.
	easyMeshLeaseBelongsToChassis = func(string, string) bool { return true }
	topology := `{"topology information":[
		{"AL MAC":"f0:a8:82:fb:00:a4","Distance from controller":"0","BH Info":[]},
		{"AL MAC":"f0:a8:82:fb:00:f0","Distance from controller":"2","Upstream 1905 device":"f0:a8:82:fb:00:e4","BH Info":[{"Backhaul Medium Type":"5G","RSSI":"-75"}],"Other Clients Info":[{"Client Address":"1A:0B:70:99:DA:A6","Medium":"Ethernet"}],"Radio Info":[{"band":"5G","BSSINFO":[{"SSID":"Multi-AP-1","BACKHAUL":"1","FRONTHAUL":"0"},{"SSID":"Chase_Test_5G","BACKHAUL":"0","FRONTHAUL":"1"}]}]}
	]}`
	nodes := easyMeshRemoteNodesFromTopology(topology, map[string]string{
		"1a:0b:70:99:da:a6": "10.10.18.236",
	})
	if len(nodes) != 1 {
		t.Fatalf("remote nodes = %#v, want one wireless Agent", nodes)
	}
	node := nodes[0]
	if node.Name != "Mesh Agent 1" || node.ManagementIP != "10.10.18.236" || node.BackhaulMedium != "5G" || node.BackhaulRSSI != "-75" {
		t.Fatalf("remote node = %#v", node)
	}
	if !node.ManagementOnline || !node.FronthaulReady || len(node.FronthaulSSIDs) != 1 || node.FronthaulSSIDs[0] != "Chase_Test_5G" {
		t.Fatalf("remote node readiness = %#v", node)
	}
}

func TestEasyMeshRemoteNodesMapSeparateMainModuleHealthIdentity(t *testing.T) {
	topology := `{"topology information":[
		{"AL MAC":"f0:a8:82:fb:00:a4","Distance from controller":"0","BH Info":[]},
		{"AL MAC":"f0:a8:82:fb:00:f0","Distance from controller":"2","Upstream 1905 device":"f0:a8:82:fb:00:e4","BH Info":[{"neighbor almac addr":"f0:a8:82:fb:00:e4","Backhaul Medium Type":"5G","RSSI":"-51"},{"neighbor almac addr":"dc:84:03:01:57:80","Backhaul Medium Type":"Ethernet","RSSI":"NA"}]},
		{"AL MAC":"dc:84:03:01:57:80","Distance from controller":"3","Upstream 1905 device":"f0:a8:82:fb:00:f0","BH Info":[{"neighbor almac addr":"f0:a8:82:fb:00:f0","Backhaul Medium Type":"Ethernet","RSSI":"NA"}]}
	]}`
	nodes := easyMeshRemoteNodesFromTopologyWithManagement(topology, nil, map[string]easyMeshManagementNode{
		"dc:84:03:01:57:80": {IP: "10.10.18.236", NodeID: "4a:1e:a2:6c:ad:c2"},
	})
	if len(nodes) != 1 {
		t.Fatalf("remote nodes = %#v, want one complete Agent", nodes)
	}
	node := nodes[0]
	if node.ManagementIP != "10.10.18.236" || node.MainMAC != "4a:1e:a2:6c:ad:c2" || !node.ManagementOnline {
		t.Fatalf("separate main-module identity was not joined to management health: %#v", node)
	}
}

func TestEasyMeshMediumMatchesExactSelectedBand(t *testing.T) {
	if !easyMeshMediumMatchesBand("5G", "5g") || easyMeshMediumMatchesBand("2.4G", "5g") {
		t.Fatal("5GHz selection accepted the wrong Backhaul medium")
	}
	if !easyMeshMediumMatchesBand("2.4G", "2g") || easyMeshMediumMatchesBand("5G", "2g") {
		t.Fatal("2.4GHz selection accepted the wrong Backhaul medium")
	}
}

// The Mesh Radio layout must stay single-BSS (BssidNum=1) on every role. A
// reserved second BSS puts a third VIF on the shared Radio and starves the
// Backhaul STA's WPS scan, and Spatial Reuse corrupts the WPS M8 credential, so
// both must be forced off whenever the profile is prepared for Mesh.
func TestEasyMeshFronthaulProfilePinsSingleBSSAndDisablesSpatialReuse(t *testing.T) {
	content := "BssidNum=2\nSSID1=Multi-AP-1\nSSID2=Multi-AP-1\nWPAPSK1=maprocks1\nWPAPSK2=maprocks1\nSREnable=1\nSRMode=1\nAuthMode=WPA2PSKWPA3PSK\nEncrypType=AES\nHideSSID=0\n"
	updates := easyMeshFronthaulProfileUpdates(content, easyMeshFronthaulCredential{
		SSID:       "Chase_Test",
		Passphrase: "client-secret",
		AuthMode:   "WPA2PSKWPA3PSK",
		Encryption: "AES",
	}, true)
	updated := updateMtkDatContent(content, updates)
	for _, expected := range []string{
		"BssidNum=1",
		"SSID1=Chase_Test",
		"WPAPSK1=client-secret",
		"SSID2=",
		"WPAPSK2=",
		"SREnable=0",
		"SRMode=0",
		"AuthMode=WPA2PSKWPA3PSK",
		"EncrypType=AES",
	} {
		if !strings.Contains(updated, expected+"\n") {
			t.Fatalf("single-BSS profile does not contain %q: %s", expected, updated)
		}
	}
}

func TestEasyMeshTurnkeyRadioUpdatesDisableSpatialReuse(t *testing.T) {
	perBand := easyMeshTurnkeyRadioUpdates(false, "controller")
	if perBand["MapMode"] != "1" || perBand["SREnable"] != "0" || perBand["SRMode"] != "0" {
		t.Fatalf("per-band turnkey updates are wrong: %v", perBand)
	}
	// WPS must be enabled in the driver profile itself. The factory default
	// WscConfMode=0 lets the Backhaul STA find the registrar's PBC beacon but
	// silently prevents it from ever sending the association request.
	if perBand["WscConfMode"] != "7" || perBand["WscConfStatus"] != "2" {
		t.Fatalf("per-band profile does not enable WPS: %v", perBand)
	}
	// The card-level profile carries one list entry per band.
	card := easyMeshTurnkeyRadioUpdates(true, "controller")
	if card["MapMode"] != "1" || card["SREnable"] != "0;0" || card["SRMode"] != "0;0" {
		t.Fatalf("card-level turnkey updates are wrong: %v", card)
	}
	if card["WscConfMode"] != "7;7" || card["WscConfStatus"] != "2;2" {
		t.Fatalf("card-level profile does not enable WPS: %v", card)
	}
}

// The Prepare step owns the mandatory reboot, and WscConfMode only takes effect
// when the driver initialises at boot, so the Fronthaul profile written during
// Prepare must already carry it.
func TestEasyMeshFronthaulProfileEnablesWPSForTheRebootThatFollows(t *testing.T) {
	content := "BssidNum=1\nSSID1=x\nWPAPSK1=y\nWscConfMode=0\nWscConfStatus=1\nAuthMode=WPA2PSKWPA3PSK\nEncrypType=AES\n"
	updates := easyMeshFronthaulProfileUpdates(content, easyMeshFronthaulCredential{
		SSID: "Chase_Test", Passphrase: "client-secret", AuthMode: "WPA2PSKWPA3PSK", Encryption: "AES",
	}, true)
	updated := updateMtkDatContent(content, updates)
	for _, expected := range []string{"WscConfMode=7", "WscConfStatus=2"} {
		if !strings.Contains(updated, expected+"\n") {
			t.Fatalf("prepared profile does not contain %q: %s", expected, updated)
		}
	}
}

// mapd reads its own MapMode from the control-plane config, independently of the
// driver .dat files. Factory images ship without the key entirely.
func TestEasyMeshMapdUpdatesCarryControlPlaneMapMode(t *testing.T) {
	for _, role := range []string{"controller", "agent"} {
		if got := easyMeshExpectedMapdUpdates(role, "5g")["MapMode"]; got != "1" {
			t.Fatalf("%s mapd updates set MapMode=%q, want 1", role, got)
		}
	}
}

// The primary row of each band is the only BSS a BssidNum=1 radio instantiates,
// so it must carry the client credential AND both role flags ("bh_bss fh_bss" =
// "1 1"). The factory "1 0" makes it backhaul-only and every client is rejected
// with DEAUTH ReasonCode 37.
func TestEasyMeshBSSPolicyMakesPrimarySlotsCombinedRole(t *testing.T) {
	content := `#ucc_bss_info
1,ff:ff:ff:ff:ff:ff 11x Multi-AP-1 0x00E0 0x0008 maprocks1 1 0 hidden-N 4095 pvid 5
2,ff:ff:ff:ff:ff:ff 11x Multi-AP-5LG-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
5,ff:ff:ff:ff:ff:ff 8x Multi-AP-1 0x00E0 0x0008 maprocks1 1 0 hidden-N 4095 N/A N/A
6,ff:ff:ff:ff:ff:ff 8x Multi-AP-24G-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
9,ff:ff:ff:ff:ff:ff 12x Multi-AP-1 0x00E0 0x0008 maprocks1 1 0 hidden-N 4095 N/A N/A
10,ff:ff:ff:ff:ff:ff 12x Multi-AP-5HG-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
13,ff:ff:ff:ff:ff:ff 13x Multi-AP-1 0x00C0 0x0008 maprocks1 1 0 hidden-N 4095 N/A N/A
`
	updated, err := updateEasyMeshBSSPolicyContent(content, easyMeshFronthaulSet{
		TwoG:  easyMeshFronthaulCredential{SSID: "Chase_Test", Passphrase: "two-secret"},
		FiveG: easyMeshFronthaulCredential{SSID: "Chase_Test_5G", Passphrase: "five-secret"},
	})
	if err != nil {
		t.Fatalf("BSS policy update failed: %v", err)
	}
	for _, expected := range []string{
		// Primary rows: client credential, combined backhaul+fronthaul role.
		"1,ff:ff:ff:ff:ff:ff 11x Chase_Test_5G 0x00E0 0x0008 five-secret 1 1 hidden-N 4095 N/A N/A",
		"5,ff:ff:ff:ff:ff:ff 8x Chase_Test 0x00E0 0x0008 two-secret 1 1",
		"9,ff:ff:ff:ff:ff:ff 12x Chase_Test_5G 0x00E0 0x0008 five-secret 1 1",
		// Secondary rows stay fronthaul-only.
		"2,ff:ff:ff:ff:ff:ff 11x Chase_Test_5G 0x0060 0x0008 five-secret 0 1",
		"6,ff:ff:ff:ff:ff:ff 8x Chase_Test 0x0060 0x0008 two-secret 0 1",
		"10,ff:ff:ff:ff:ff:ff 12x Chase_Test_5G 0x0060 0x0008 five-secret 0 1",
		// The 6GHz band is untouched: this hardware has no 6GHz radio.
		"13,ff:ff:ff:ff:ff:ff 13x Multi-AP-1 0x00C0 0x0008 maprocks1 1 0",
	} {
		if !strings.Contains(updated, expected) {
			t.Fatalf("BSS policy does not contain %q: %s", expected, updated)
		}
	}
	if strings.Contains(updated, "Multi-AP-1 0x00E0") {
		t.Fatalf("a factory Multi-AP-1 primary row survived: %s", updated)
	}
}

func TestEasyMeshBSSPolicyRequiresPrimarySlots(t *testing.T) {
	// Only the secondary rows are present: the primary BSS would silently keep
	// the factory backhaul-only credential, so this must be rejected.
	content := `#ucc_bss_info
2,ff:ff:ff:ff:ff:ff 11x Multi-AP-5LG-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
6,ff:ff:ff:ff:ff:ff 8x Multi-AP-24G-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
10,ff:ff:ff:ff:ff:ff 12x Multi-AP-5HG-2 0x0060 0x0008 maprocks2 0 1 hidden-N 4095 N/A N/A
`
	if _, err := updateEasyMeshBSSPolicyContent(content, easyMeshFronthaulSet{
		TwoG:  easyMeshFronthaulCredential{SSID: "Chase_Test", Passphrase: "two-secret"},
		FiveG: easyMeshFronthaulCredential{SSID: "Chase_Test_5G", Passphrase: "five-secret"},
	}); err == nil {
		t.Fatal("a BSS policy without primary slots was accepted")
	}
}

// Only the management plane is tagged. A trunk needs one tagged plane, not two,
// and the second one had to be switched on with the Mesh and off again -- every
// device on a LAN port lost the network for as long as the ends disagreed.
func TestOnlyTheManagementPlaneIsTagged(t *testing.T) {
	commands := []string{
		easyMeshPrepareACManagementCommand(),
		easyMeshPrepareAntennaManagementCommand(),
		easyMeshAntennaUntaggedClientCommand(),
	}
	joined := strings.Join(commands, "\n")
	for _, expected := range []string{"172.31.255.1", ".vid=200", AntennaManagementBridge, "eth1.200", "$p.200", "ports=ra0", "ports=rax0"} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("network commands do not contain %q", expected)
		}
	}
	for _, forbidden := range []string{".vid=100", "eth1.100", "$p.100"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("client traffic is still being tagged: %q", forbidden)
		}
	}
	for _, forbidden := range []string{"wifi restart", "network restart", "ifdown lan", "ifup lan"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("network migration contains disruptive fallback %q", forbidden)
		}
	}
}

func TestEasyMeshManagementBridgeSortsAfterMainLAN(t *testing.T) {
	if AntennaManagementBridge <= "br-lan" {
		t.Fatalf("management bridge %q must sort after br-lan for the MediaTek script", AntennaManagementBridge)
	}
	command := easyMeshManagementBridgeMigrationCommand()
	for _, expected := range []string{
		"network.mesh_mgmt_bridge.name=" + AntennaManagementBridge,
		"network.antenna_mgmt.device=" + AntennaManagementBridge,
		"ubus call network reload",
	} {
		if !strings.Contains(command, expected) {
			t.Fatalf("management bridge migration does not contain %q: %s", expected, command)
		}
	}
	if strings.Contains(command, "wifi restart") {
		t.Fatal("management bridge migration must never restart Wi-Fi")
	}
}

func TestEasyMeshMapdUserConfigHasNoBlankTerminator(t *testing.T) {
	content := "###!UserConfigs!!!\n\nExisting=keep\nDeviceRole=1\n\n"
	updated := updateEasyMeshMapdUserContent(content, map[string]string{
		"DeviceRole": "2",
		"DhcpCtl":    "0",
	})
	if strings.Contains(updated, "\n\n") {
		t.Fatalf("mapd user config contains an early blank terminator: %q", updated)
	}
	if !strings.HasPrefix(updated, "###!UserConfigs!!!\n") {
		t.Fatalf("mapd user header is missing: %q", updated)
	}
	for _, expected := range []string{"Existing=keep", "DeviceRole=2", "DhcpCtl=0"} {
		if !strings.Contains(updated, expected+"\n") {
			t.Fatalf("mapd user config does not contain %q: %q", expected, updated)
		}
	}
}

// Preparing the management VLAN must not disturb the Antenna's client bridge:
// that is the path every device behind it uses, and it is untagged for the whole
// life of the unit.
func TestManagementPreparationLeavesTheClientLinkAlone(t *testing.T) {
	prepare := easyMeshPrepareAntennaManagementCommand()
	if strings.Contains(prepare, "delete network.@device[0].ports") {
		t.Fatal("preparing management must not rebuild the Antenna's client bridge")
	}
	if !strings.Contains(prepare, "vid=200") {
		t.Fatal("preparing management must create the management VLAN")
	}
}

func TestEasyMeshOptionalUCIDeletesAreIdempotentUnderSetE(t *testing.T) {
	commands := []string{
		easyMeshPrepareACManagementCommand(),
		easyMeshPrepareAntennaManagementCommand(),
		easyMeshAntennaUntaggedClientCommand(),
	}
	for _, command := range commands {
		if !strings.Contains(command, "set -e") {
			t.Fatal("migration command must still fail closed on required operations")
		}
		for _, segment := range strings.Split(command, ";") {
			segment = strings.TrimSpace(segment)
			if strings.HasPrefix(segment, "uci -q delete network.mesh_") && !strings.Contains(segment, "|| true") {
				t.Fatalf("optional Mesh UCI delete is not idempotent: %q", segment)
			}
			if strings.HasPrefix(segment, "uci -q delete network.antenna_mgmt") && !strings.Contains(segment, "|| true") {
				t.Fatalf("optional management UCI delete is not idempotent: %q", segment)
			}
		}
	}
}

func TestEasyMeshInterruptedMigrationPrefersVerifiedManagementAddress(t *testing.T) {
	discovered := []ManagedModule{{ModuleID: "antenna:3", PortIndex: 3, IP: "10.10.18.4"}}
	remembered := []ManagedModule{{ModuleID: "antenna:3", PortIndex: 3, IP: "172.31.255.4"}}
	merged := mergeEasyMeshModules(discovered, remembered)
	if len(merged) != 1 || merged[0].IP != "172.31.255.4" {
		t.Fatalf("verified management address was not preferred: %#v", merged)
	}
}

func TestEasyMeshRemoteRecoveryRetriesTransientFailure(t *testing.T) {
	original := easyMeshExecRemote
	t.Cleanup(func() { easyMeshExecRemote = original })
	attempts := 0
	easyMeshExecRemote = func(_ string, _ string) (string, error) {
		attempts++
		if attempts == 1 {
			return "", errors.New("temporarily unavailable")
		}
		return "", nil
	}
	if err := waitForEasyMeshRemoteReachable("172.31.255.4", 2*time.Second); err != nil {
		t.Fatalf("transient management outage was not retried: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}

func TestEasyMeshBackhaulDiscoveryRetriesTransientOfflineState(t *testing.T) {
	attempts := 0
	discover := func() []ManagedModule {
		attempts++
		if attempts < 3 {
			return nil
		}
		return []ManagedModule{{
			ModuleID:  "antenna:2",
			Port:      "lan2",
			PortIndex: 2,
			IP:        "172.31.255.4",
			MAC:       "82:28:19:E3:DD:1F",
		}}
	}

	backhaul, err := waitForEasyMeshBackhaulModuleWithDiscovery(
		"antenna:2",
		100*time.Millisecond,
		time.Millisecond,
		discover,
	)
	if err != nil {
		t.Fatalf("transient Antenna discovery miss was not retried: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("discovery attempts = %d, want 3", attempts)
	}
	if backhaul.ModuleID != "antenna:2" || backhaul.IP != "172.31.255.4" {
		t.Fatalf("resolved backhaul = %#v", backhaul)
	}
}

func TestEasyMeshBackhaulDiscoveryTimesOut(t *testing.T) {
	_, err := waitForEasyMeshBackhaulModuleWithDiscovery(
		"antenna:2",
		3*time.Millisecond,
		time.Millisecond,
		func() []ManagedModule { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "did not become reachable") {
		t.Fatalf("timeout error = %v", err)
	}
}

func TestEasyMeshRemoteConfigUsesExecReadAndVerifiesWrite(t *testing.T) {
	originalExec := easyMeshExecRemote
	originalWrite := easyMeshWriteRemoteFile
	t.Cleanup(func() {
		easyMeshExecRemote = originalExec
		easyMeshWriteRemoteFile = originalWrite
	})

	remoteContent := "MapMode=0\nSSID=Roobuck\n"
	readCount := 0
	easyMeshExecRemote = func(ip string, command string) (string, error) {
		if ip != "172.31.255.4" || command != "cat '/etc/wireless/mt7615/mt7615.1.dat'" {
			t.Fatalf("unexpected remote read: ip=%q command=%q", ip, command)
		}
		readCount++
		return remoteContent, nil
	}
	easyMeshWriteRemoteFile = func(ip string, path string, content string) error {
		if ip != "172.31.255.4" || path != "/etc/wireless/mt7615/mt7615.1.dat" {
			t.Fatalf("unexpected remote write: ip=%q path=%q", ip, path)
		}
		remoteContent = content
		return nil
	}

	if err := updateRemoteEasyMeshConfigFile(
		"172.31.255.4",
		"/etc/wireless/mt7615/mt7615.1.dat",
		map[string]string{"MapMode": "1"},
	); err != nil {
		t.Fatalf("remote EasyMesh config update failed: %v", err)
	}
	if readCount != 2 {
		t.Fatalf("remote read count = %d, want 2", readCount)
	}
	if err := verifyEasyMeshConfigUpdates(remoteContent, map[string]string{"MapMode": "1"}); err != nil {
		t.Fatalf("written config was not updated: %v", err)
	}
}

func TestEasyMeshRemoteConfigRejectsUnverifiedWrite(t *testing.T) {
	originalExec := easyMeshExecRemote
	originalWrite := easyMeshWriteRemoteFile
	t.Cleanup(func() {
		easyMeshExecRemote = originalExec
		easyMeshWriteRemoteFile = originalWrite
	})

	readCount := 0
	easyMeshExecRemote = func(_ string, _ string) (string, error) {
		readCount++
		return "MapMode=0\n", nil
	}
	easyMeshWriteRemoteFile = func(_ string, _ string, _ string) error { return nil }

	err := updateRemoteEasyMeshConfigFile("172.31.255.4", Mtk5GPath, map[string]string{"MapMode": "1"})
	if err == nil || !strings.Contains(err.Error(), "MapMode") {
		t.Fatalf("unverified write error = %v", err)
	}
	if readCount != 2 {
		t.Fatalf("remote read count = %d, want 2", readCount)
	}
}

func TestEasyMeshStartUsesTurnkeyWithoutWiFiRestart(t *testing.T) {
	controller := easyMeshStartCommand("controller")
	agent := easyMeshStartCommand("agent")
	if !strings.Contains(controller, "EasyMesh_openwrt.sh lrap 0") {
		t.Fatalf("controller command = %q", controller)
	}
	if !strings.Contains(agent, "EasyMesh_openwrt.sh lrap 1") {
		t.Fatalf("agent command = %q", agent)
	}
	if strings.Contains(controller+agent, "wifi restart") {
		t.Fatal("EasyMesh activation must never call wifi restart")
	}
	for _, command := range []string{controller, agent} {
		for _, expected := range []string{
			"sleep 5",
			"echo scheduled",
			"/sbin/start-stop-daemon -S -b",
			easyMeshStartReadyPath,
			easyMeshStartFailedPath,
			easyMeshStartPIDPath,
		} {
			if !strings.Contains(command, expected) {
				t.Fatalf("delayed verified start command does not contain %q: %s", expected, command)
			}
		}
	}
}

func TestEasyMeshRadioPreparationUsesExplicitRebootWithoutWiFiRestart(t *testing.T) {
	command := easyMeshDetachedRebootCommand(8)
	for _, expected := range []string{"sleep 8", "/sbin/reboot", "/sbin/start-stop-daemon -S -b"} {
		if !strings.Contains(command, expected) {
			t.Fatalf("Radio preparation reboot does not contain %q: %s", expected, command)
		}
	}
	if strings.Contains(command, "wifi restart") {
		t.Fatalf("Radio preparation must never use wifi restart: %s", command)
	}
	// Antennas are driven through ubus file.exec, which runs commands as literal
	// `/bin/sh -c ...`. Without a pidfile, start-stop-daemon matches that very
	// shell via -x and refuses with "/bin/sh is already running" (exit 1), which
	// aborts Prepare before either unit reboots.
	if !strings.Contains(command, "-m -p "+easyMeshRebootPID) {
		t.Fatalf("detached reboot must select by pidfile, not by executable match: %s", command)
	}
	if !strings.Contains(command, "rm -f "+easyMeshRebootPID) {
		t.Fatalf("detached reboot must clear a stale pidfile first: %s", command)
	}
}

func TestEasyMeshRemoteStartDispatchUsesRuntimeVerificationForAmbiguousResponse(t *testing.T) {
	original := easyMeshExecRemote
	t.Cleanup(func() { easyMeshExecRemote = original })

	for _, dispatchError := range []error{
		errors.New("ubus bad result body="),
		errors.New("Post http://172.31.255.4/ubus: context deadline exceeded"),
		errors.New("unexpected EOF"),
		errors.New("read tcp: connection reset by peer"),
	} {
		easyMeshExecRemote = func(_ string, command string) (string, error) {
			if !strings.Contains(command, "EasyMesh_openwrt.sh lrap 1") {
				t.Fatalf("unexpected start command: %s", command)
			}
			return "", dispatchError
		}
		if err := dispatchRemoteEasyMeshStart("172.31.255.4", "agent"); err != nil {
			t.Fatalf("ambiguous dispatch response %q was treated as a definite failure: %v", dispatchError, err)
		}
	}
}

func TestEasyMeshRemoteStartDispatchRejectsDefiniteUbusFailure(t *testing.T) {
	original := easyMeshExecRemote
	t.Cleanup(func() { easyMeshExecRemote = original })

	easyMeshExecRemote = func(_ string, _ string) (string, error) {
		return "", errors.New("ubus code=6 body={}")
	}
	if err := dispatchRemoteEasyMeshStart("172.31.255.4", "agent"); err == nil {
		t.Fatal("definite ubus failure was accepted")
	}
}

func TestEasyMeshRemoteEngineRequiresSocketAndProcess(t *testing.T) {
	original := easyMeshExecRemote
	t.Cleanup(func() { easyMeshExecRemote = original })

	var command string
	easyMeshExecRemote = func(_ string, value string) (string, error) {
		command = value
		return "", nil
	}
	if !easyMeshRemoteEngineRunning("172.31.255.4") {
		t.Fatal("healthy remote engine was not accepted")
	}
	for _, expected := range []string{"test -S " + easyMeshMapdSocket, "pidof mapd"} {
		if !strings.Contains(command, expected) {
			t.Fatalf("remote engine check does not contain %q: %s", expected, command)
		}
	}

	easyMeshExecRemote = func(_ string, _ string) (string, error) {
		return "", errors.New("not running")
	}
	if easyMeshRemoteEngineRunning("172.31.255.4") {
		t.Fatal("failed remote engine was accepted")
	}
}

func TestEasyMeshBackhaulConnectionStatusParsing(t *testing.T) {
	connected := []string{
		"backhaul connection status 1",
		"connected",
	}
	for _, raw := range connected {
		if !easyMeshBackhaulConnected(raw) {
			t.Fatalf("expected connected status for %q", raw)
		}
	}
	disconnected := []string{
		"",
		"backhaul connection status 0",
		"backhaul connection status 2",
		"not connected",
		"disconnected",
	}
	for _, raw := range disconnected {
		if easyMeshBackhaulConnected(raw) {
			t.Fatalf("expected disconnected status for %q", raw)
		}
	}
}

func TestEasyMeshWirelessBackhaulAssociationParsing(t *testing.T) {
	connected := "apclix0  IEEE 802.11ax  ESSID:\"mesh\"  Access Point: 12:34:56:78:9A:BC"
	if !easyMeshWirelessBackhaulAssociated(connected) {
		t.Fatal("a non-zero associated BSSID must be accepted")
	}
	for _, raw := range []string{
		"apclix0  Access Point: Not-Associated",
		"apclix0  Access Point: 00:00:00:00:00:00",
		"apclix0  ESSID:off/any",
	} {
		if easyMeshWirelessBackhaulAssociated(raw) {
			t.Fatalf("unassociated wireless status was accepted: %q", raw)
		}
	}
}

// At BssidNum=1 the single Fronthaul BSS is also the Backhaul AP, so the WPS
// registrar must open on ra0/rax0. There is no ra1/rax1 on this layout.
func TestEasyMeshOnboardingTargetsCombinedFronthaulBSS(t *testing.T) {
	if got := easyMeshBackhaulBSSInterface("2g"); got != "ra0" {
		t.Fatalf("2.4GHz onboarding targeted %q instead of ra0", got)
	}
	if got := easyMeshBackhaulBSSInterface("5g"); got != "rax0" {
		t.Fatalf("5GHz onboarding targeted %q instead of rax0", got)
	}
	if got := easyMeshRadioReadyInterfaces(); len(got) != 2 || got[0] != "ra0" || got[1] != "rax0" {
		t.Fatalf("radio readiness checked %v instead of the base Fronthaul BSSes", got)
	}
}

// The enrollee must enable the station before arming WPS. Measured on the pair
// with both chassis on channel 44: without ApCliEnable=1 the scan picks the Root
// and the driver answers SetApCliEnableByWdev(enable = 0) on both stations, every
// refresh, for the whole window; with it the very next lines are ASSOC and
// Rx M2/M4/M6/M8.
func TestEasyMeshBackhaulWPSCommandsMatchVendorSequence(t *testing.T) {
	registrar := easyMeshBackhaulWPSRegistrarCommand("5g")
	for _, expected := range []string{"iwpriv rax0 set WscConfMode=4", "WscMode=2", "WscConfStatus=2", "WscGetConf=1"} {
		if !strings.Contains(registrar, expected) {
			t.Fatalf("registrar command missing %q: %s", expected, registrar)
		}
	}
	// Exactly one PBC window may be open at a time: two PBC beacons with different
	// UUID-E make the enrollee declare a session overlap and refuse to associate.
	if easyMeshOtherBand("5g") != "2g" || easyMeshOtherBand("2g") != "5g" {
		t.Fatal("easyMeshOtherBand must return the unselected band")
	}
	if got := easyMeshBackhaulWPSStopCommand("2g"); got != "iwpriv ra0 set WscStop=1" {
		t.Fatalf("2.4GHz WPS stop command is wrong: %s", got)
	}
	if got := easyMeshBackhaulWPSStopCommand("5g"); got != "iwpriv rax0 set WscStop=1" {
		t.Fatalf("5GHz WPS stop command is wrong: %s", got)
	}
	enrollee := easyMeshBackhaulWPSEnrolleeCommand("5g")
	for _, expected := range []string{"iwpriv apclix0 set ApCliEnable=1", "iwpriv apclix0 set WscConfMode=1", "WscMode=2", "WscGetConf=1"} {
		if !strings.Contains(enrollee, expected) {
			t.Fatalf("enrollee command missing %q: %s", expected, enrollee)
		}
	}
	// Arming WPS on a station the driver has parked does nothing, so the enable
	// has to come first.
	if strings.Index(enrollee, "ApCliEnable=1") > strings.Index(enrollee, "WscConfMode=1") {
		t.Fatalf("the station must be enabled before WPS is armed: %s", enrollee)
	}
}

func TestControllerOnboardingWindowTimesOutWhenNoAgentJoins(t *testing.T) {
	err := maintainControllerOnboardingWindow("5g", nil, 0)
	if err == nil {
		t.Fatal("an expired Controller onboarding window without a new Agent must fail")
	}
	if !strings.Contains(err.Error(), "no Mesh Agent joined") {
		t.Fatalf("unexpected Controller onboarding timeout error: %v", err)
	}
}

// The handoff must not touch the client bridge. Rebuilding br-lan detaches the
// radios and the Backhaul station — the very path the DHCP exchange travels — so
// the Root's OFFER never comes back and the handoff fails with
// "no-root-dhcp-lease" on a perfectly healthy Mesh. The address is acquired
// against the live bridge instead.
func TestEasyMeshAgentHandoffDoesNotRebuildTheClientBridge(t *testing.T) {
	command := easyMeshScheduleAgentHandoffCommand(15)
	for _, expected := range []string{"sleep 15", "dhcp.lan.ignore=1", "network.lan.proto=dhcp", "network.lan.hostname=RoobuckAC", "udhcpc -i br-lan", "start-stop-daemon", easyMeshHandoffReady} {
		if !strings.Contains(command, expected) {
			t.Fatalf("Agent handoff command does not contain %q: %s", expected, command)
		}
	}
	for _, forbidden := range []string{"wifi restart", "network restart", "ifdown lan", "ifup lan", "ubus call network reload"} {
		if strings.Contains(command, forbidden) {
			t.Fatalf("Agent handoff contains disruptive fallback %q", forbidden)
		}
	}
}

func TestEasyMeshAgentFailureRestoresStandaloneUntilHandoffIsVerified(t *testing.T) {
	rejoining := EasyMeshConfig{Role: "agent", AgentHandoff: true}
	if !easyMeshOnboardingFailureNeedsRollback(rejoining, false) {
		t.Fatal("an unverified Agent retry must recover to a manageable standalone network")
	}

	firstJoin := EasyMeshConfig{Role: "agent", AgentHandoff: false}
	if !easyMeshOnboardingFailureNeedsRollback(firstJoin, false) {
		t.Fatal("a first-time Agent pairing failure should still restore the standalone snapshot")
	}
	if easyMeshOnboardingFailureNeedsRollback(firstJoin, true) {
		t.Fatal("a fully verified handoff must not be rolled back")
	}

	establishedRoot := EasyMeshConfig{Role: "controller", Enabled: true}
	if easyMeshOnboardingFailureNeedsRollback(establishedRoot, false) {
		t.Fatal("an onboarding-window failure must never restore an established Root")
	}
}

func TestEasyMeshStandaloneRestoreAvoidsNetworkAndWiFiRestart(t *testing.T) {
	commands := easyMeshRemoteRestoreCommand(true) + "\n" + easyMeshLocalRestoreCommand(true)
	for _, expected := range []string{
		"mesh-backup/network",
		"mesh-backup/dhcp",
		"mesh-backup/wifi-2g.dat",
		"mesh-backup/wifi-5g.dat",
		"mesh-backup/mapd_user.cfg",
		"mesh-backup/1905d.cfg",
		"ubus call network reload",
		"/sbin/wifi reload",
		"iwpriv",
		"EasyMesh_openwrt.sh",
		easyMeshRestoreReady,
		"/bin/sh -c",
		"code=0",
		"-m -p " + easyMeshRestorePID,
		"sleep 8",
	} {
		if !strings.Contains(commands, expected) {
			t.Fatalf("standalone restore does not contain %q", expected)
		}
	}
	for _, forbidden := range []string{"wifi restart", "network restart"} {
		if strings.Contains(commands, forbidden) {
			t.Fatalf("standalone restore contains disruptive fallback %q", forbidden)
		}
	}
	// The client bridge may be bounced, but only when the restored address did
	// not actually come back -- a network reload cannot drop an address netifd
	// obtained with DHCP, and an Agent that keeps the Root's address after a
	// Leave is unreachable by anyone. An UNGUARDED bounce would be the
	// disruptive fallback this test exists to forbid.
	if strings.Contains(commands, "ifdown lan") &&
		!strings.Contains(commands, "if ! lrap_lan_address_restored; then") {
		t.Fatal("the client bridge is bounced without first checking the restored address")
	}
	for _, tolerated := range []string{
		"EasyMesh_openwrt.sh lrap 0 >/tmp/lrap-easymesh-leave.log 2>&1 || true",
		"/sbin/wifi reload >/tmp/lrap-wifi-restore.log 2>&1 || true",
	} {
		if !strings.Contains(commands, tolerated) {
			t.Fatalf("standalone restore does not tolerate asynchronous MediaTek result %q", tolerated)
		}
	}
}

func TestMediaTekWiFiServicesCompatibilityGuardsRemovedBSS(t *testing.T) {
	original := "function miniupnpd_chk(devname,vif,enable)\n" + easyMeshWiFiServicesNeedle + "\nend\n"
	patched, err := patchMediaTekWiFiServicesContent(original)
	if err != nil {
		t.Fatalf("patch wifi_services.lua: %v", err)
	}
	for _, expected := range []string{
		`local lrap_dev = devs[devname]`,
		`lrap_dev["vifs"][vif] == nil`,
		`local ssid_index = lrap_dev["vifs"][vif].vifidx`,
	} {
		if !strings.Contains(patched, expected) {
			t.Fatalf("compatibility guard does not contain %q: %s", expected, patched)
		}
	}
	again, err := patchMediaTekWiFiServicesContent(patched)
	if err != nil || again != patched {
		t.Fatalf("compatibility patch must be idempotent: err=%v", err)
	}
}

// EasyMesh_openwrt.sh regenerates several 1905d.cfg fields from the current
// hardware MAC on every Turnkey reset, so that file is excluded from the byte
// comparison entirely; the authoritative mesh config is covered by the other
// files. Optional snapshot files are excluded too, because an older snapshot
// directory legitimately does not contain them.
//
// network and dhcp are excluded for a different reason: the restore puts the
// permanent Antenna management VLAN back on top of the snapshot, so those two
// files are meant to differ from it. Comparing them failed a Leave that had in
// fact restored everything -- measured on both chassis, on exactly the units
// whose snapshot predates the permanent plane.
func TestEasyMeshRestoreVerificationSkipsWhatItIsAllowedToChange(t *testing.T) {
	command := easyMeshVerifyRestoreCommand()
	for _, skipped := range []string{"1905d.cfg", "wifi-card0.dat", "network", "dhcp"} {
		if strings.Contains(command, "cmp -s '/etc/roobuck/mesh-backup/"+skipped+"'") {
			t.Fatalf("%s must not fail an otherwise successful restore: %s", skipped, command)
		}
	}
	// The restore worker writes its ready marker only after every file has been
	// copied, so requiring the marker is what says network and dhcp landed.
	if !strings.Contains(command, "test -f "+easyMeshRestoreReady) {
		t.Fatalf("the restore must still require the worker's completion marker: %s", command)
	}
	for _, meshFile := range []string{"wifi-2g.dat", "wifi-5g.dat", "mapd_user.cfg", "mapd_default.cfg", "wts_bss_info_config"} {
		if !strings.Contains(command, "cmp -s '/etc/roobuck/mesh-backup/"+meshFile+"'") {
			t.Fatalf("mesh snapshot file %s is no longer verified exactly: %s", meshFile, command)
		}
	}
}

func TestEasyMeshSnapshotIsFreshAndComplete(t *testing.T) {
	command := easyMeshSnapshotCommand()
	for _, file := range easyMeshSnapshotFiles {
		if !strings.Contains(command, file.Source) || !strings.Contains(command, file.Name) {
			t.Fatalf("snapshot does not include %s as %s: %s", file.Source, file.Name, command)
		}
	}
	for _, expected := range []string{`${base}.new`, `${base}.old`, "rm -rf", "mv", "complete"} {
		if !strings.Contains(command, expected) {
			t.Fatalf("fresh snapshot transaction does not contain %q: %s", expected, command)
		}
	}
	if strings.Contains(command, "test -f /etc/roobuck/mesh-backup/network ||") {
		t.Fatal("snapshot must replace stale backups instead of reusing them")
	}
}

func TestEasyMeshRestoreVerificationChecksPersistentAndRuntimeState(t *testing.T) {
	command := easyMeshVerifyRestoreCommand()
	for _, expected := range []string{"cmp -s", "iwconfig", "ESSID", easyMeshRestoreReady, "pidof mapd"} {
		if !strings.Contains(command, expected) {
			t.Fatalf("restore verification does not contain %q: %s", expected, command)
		}
	}
}

// The Backhaul now runs on the main module's own Radio. Antennas are plain
// client APs, so nothing in the onboarding path may touch them.
func TestOnboardingDrivesTheLocalRadioOnly(t *testing.T) {
	originalLocal := easyMeshExecLocal
	originalRemote := easyMeshExecRemote
	t.Cleanup(func() {
		easyMeshExecLocal = originalLocal
		easyMeshExecRemote = originalRemote
	})

	easyMeshExecRemote = func(ip string, command string) (string, error) {
		t.Fatalf("onboarding must not reach an Antenna: %s -> %s", ip, command)
		return "", nil
	}
	stopped := false
	armed := false
	easyMeshExecLocal = func(command string) (string, error) {
		switch {
		case strings.Contains(command, "trigger_map_wps"):
			// mapd's trigger opens PBC on BOTH bands, which makes the enrollee
			// latch onto the wrong one. It must never be used.
			t.Fatalf("trigger_map_wps must not be used: %s", command)
		case strings.Contains(command, "WscStop=1"):
			if !strings.Contains(command, "iwpriv ra0 ") {
				t.Fatalf("5GHz onboarding must close the 2.4GHz WPS window: %s", command)
			}
			stopped = true
		case strings.Contains(command, "WscConfMode=4"):
			if !strings.Contains(command, "iwpriv rax0 ") {
				t.Fatalf("5GHz registrar must arm rax0: %s", command)
			}
			if !stopped {
				t.Fatal("the registrar was armed before the other band was closed")
			}
			armed = true
		}
		return "", nil
	}

	if err := openControllerOnboardingWindow("5g"); err != nil {
		t.Fatalf("opening the local onboarding window failed: %v", err)
	}
	if !armed {
		t.Fatal("the WPS registrar was never armed on the local Radio")
	}
}

// DBDC_card0.dat wins over the per-band profiles for the on-air SSID, so it must
// be written with the same credential or the radios keep broadcasting a stale
// name and the WPS M8 credential is built from mismatched sources.
func TestCardProfileCarriesTheSameCredentialAsPerBand(t *testing.T) {
	content := "SSID1=old2g\nWPAPSK1=oldpass\nSSID2=old5g\nWPAPSK2=oldpass\n"
	updated := updateMtkDatContent(content, map[string]string{
		"SSID1": "Chase_Test", "WPAPSK1": "secret",
		"SSID2": "Chase_Test_5G", "WPAPSK2": "secret",
	})
	for _, expected := range []string{"SSID1=Chase_Test", "SSID2=Chase_Test_5G", "WPAPSK1=secret", "WPAPSK2=secret"} {
		if !strings.Contains(updated, expected+"\n") {
			t.Fatalf("card profile does not contain %q: %s", expected, updated)
		}
	}
}

// MAP Traffic Separation VLAN-tags Fronthaul traffic, which this product's
// non-filtering bridge silently drops. Every Turnkey start must switch it off.
func TestEasyMeshStartDisablesMapTrafficSeparation(t *testing.T) {
	command := easyMeshStartCommandWithReload("agent", true)
	for _, expected := range []string{
		"iwpriv " + Mtk24GIfName + " set mapTSEnable=0",
		"iwpriv " + Mtk5GIfName + " set mapTSEnable=0",
	} {
		if !strings.Contains(command, expected) {
			t.Fatalf("start command does not disable MAP TS (%q): %s", expected, command)
		}
	}
}

// The chassis carries lan1..lan5, but an earlier revision hardcoded lan1..lan4.
// That silently dropped lan5 from the rebuilt bridge, so anything plugged into
// it went dark until a Leave restored the snapshot. The port list must come from
// the live br-lan configuration instead.
func TestEasyMeshVLANMigrationDerivesLANPortsFromTheBridge(t *testing.T) {
	for name, command := range map[string]string{
		"management": easyMeshPrepareACManagementCommand(),
	} {
		if !strings.Contains(command, "uci -q get network.@device[0].ports") {
			t.Fatalf("%s migration does not read the live br-lan port list: %s", name, command)
		}
		for i := 1; i <= 5; i++ {
			hardcoded := fmt.Sprintf("ifname=lan%d", i)
			if strings.Contains(command, hardcoded) {
				t.Fatalf("%s migration still hardcodes %q", name, hardcoded)
			}
		}
	}
}

// An AC with no Antennas attached is a valid Mesh node: the Backhaul rides the
// chassis' own Radio. Preparation must not stall waiting for management leases
// that can never arrive, so an empty module list has to satisfy the wait
// immediately rather than burn the whole timeout and fail the migration.
func TestManagementLeaseWaitSucceedsWithNoAntennas(t *testing.T) {
	start := time.Now()
	leases, err := waitForEasyMeshManagementLeases(nil, 30*time.Second)
	if err != nil {
		t.Fatalf("a chassis with no Antennas failed the management lease wait: %v", err)
	}
	if len(leases) != 0 {
		t.Fatalf("unexpected leases for a chassis with no Antennas: %#v", leases)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the empty wait blocked for %v instead of returning immediately", elapsed)
	}
}

// Every Antenna calls itself RoobuckAP and dnsmasq lets one lease hold a name,
// so three of four rows read "*". These rows are the shape measured on a chassis
// where all four were online and Enable Mesh still timed out.
const fourAntennaLeases = `1798027132 d2:bb:4f:00:00:01 10.10.18.174 * *
1797984894 be:02:44:00:00:05 172.31.255.5 RoobuckAP 01:f0:a8:82:00:00:05
1797984887 36:25:5f:00:00:04 172.31.255.4 * 01:f0:a8:82:00:00:04
1797984887 ce:5c:f9:00:00:03 172.31.255.3 * 01:f0:a8:82:00:00:03
1797984883 a6:23:5f:00:00:02 172.31.255.2 * 01:f0:a8:82:00:00:02
`

func useAntennaLeaseFile(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dhcp.leases")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	original := managedAntennaDHCPLeasePath
	managedAntennaDHCPLeasePath = path
	t.Cleanup(func() { managedAntennaDHCPLeasePath = original })
}

func TestManagementLeaseWaitFindsEveryAntennaSharingOneHostname(t *testing.T) {
	useAntennaLeaseFile(t, fourAntennaLeases)
	macs := []string{"A6:23:5F:00:00:02", "CE:5C:F9:00:00:03", "36:25:5F:00:00:04", "BE:02:44:00:00:05"}
	modules := make([]ManagedModule, 0, len(macs))
	for _, mac := range macs {
		modules = append(modules, ManagedModule{MAC: mac})
	}
	leases, err := waitForEasyMeshManagementLeases(modules, 2*time.Second)
	if err != nil {
		t.Fatalf("four online Antennas were not all found: %v", err)
	}
	for i, mac := range macs {
		if want := fmt.Sprintf("172.31.255.%d", i+2); leases[mac] != want {
			t.Fatalf("%s: got address %q, want %q", mac, leases[mac], want)
		}
	}
	if err := waitForManagedAntennaMACsInPool(macs, 2*time.Second); err != nil {
		t.Fatalf("the pool wait missed an Antenna without a name: %v", err)
	}
}

// Dropping the name must not let any lease stand in for a missing Antenna.
func TestManagementLeaseWaitStillFailsForAMissingAntenna(t *testing.T) {
	useAntennaLeaseFile(t, fourAntennaLeases)
	// The first is unknown; the second is a client on the ordinary LAN.
	for _, mac := range []string{"02:00:00:00:00:99", "D2:BB:4F:00:00:01"} {
		if _, err := waitForEasyMeshManagementLeases([]ManagedModule{{MAC: mac}}, 1100*time.Millisecond); err == nil {
			t.Fatalf("%s holds no management address but was accepted", mac)
		}
	}
}

// Silencing the unselected band must close only its WPS session. An ApCliEnable
// write lands on BOTH stations of the card, so disabling the unselected band
// also took the selected one down and the enrollee never scanned.
func TestBackhaulSTASilenceNeverDisablesTheStation(t *testing.T) {
	for _, band := range []string{"2g", "5g"} {
		command := easyMeshBackhaulSTASilenceCommand(band)
		if !strings.Contains(command, "WscStop=1") {
			t.Fatalf("%s WPS session is not closed: %s", band, command)
		}
		if strings.Contains(command, "ApCliEnable") {
			t.Fatalf("%s silence must not touch ApCliEnable: %s", band, command)
		}
	}
}

// The Agent's Backhaul pairing must be driven by the WPS enrollee sequence
// alone. `mapd_cli onboarding 1` makes mapd bring the station up in a tight
// join loop with an empty SSID and reset both stations of the card every few
// seconds, which starves the WPS scan and tears down a PBC session that has
// already picked its Root. The enrollee sequence on its own is what pairs.
func TestAgentOnboardingDoesNotUseMapdOnboarding(t *testing.T) {
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	if strings.Contains(string(source), `" onboarding 1"`) {
		t.Fatal("the Agent path still issues `mapd_cli onboarding 1`")
	}
}

// The vendor recipe writes SSID/WPAPSK only on the Controller — an Agent's
// client credential comes down from the Root after the Backhaul is up.
func TestAgentRadioProfileCarriesNoLocalCredential(t *testing.T) {
	content := "BssidNum=1\nSSID1=Factory\nWPAPSK1=factorypsk\nWscConfMode=0\nAuthMode=WPA2PSKWPA3PSK\nEncrypType=AES\n"
	credential := easyMeshFronthaulCredential{SSID: "Chase_Test_2", Passphrase: "client-secret"}

	agent := easyMeshFronthaulProfileUpdates(content, credential, false)
	if _, present := agent["SSID1"]; present {
		t.Fatalf("the Agent profile must not carry a local SSID: %#v", agent)
	}
	if _, present := agent["WPAPSK1"]; present {
		t.Fatalf("the Agent profile must not carry a local passphrase: %#v", agent)
	}
	// The layout and WPS keys still have to be applied on the Agent.
	if agent["BssidNum"] != "1" || agent["WscConfMode"] != "7" || agent["WscConfStatus"] != "2" {
		t.Fatalf("the Agent profile lost its single-BSS/WPS layout: %#v", agent)
	}

	controller := easyMeshFronthaulProfileUpdates(content, credential, true)
	if controller["SSID1"] != "Chase_Test_2" || controller["WPAPSK1"] != "client-secret" {
		t.Fatalf("the Controller profile must carry the credential: %#v", controller)
	}
}

// Card-level WPS keys are Controller-only in the vendor recipe.
func TestCardProfileWPSKeysAreControllerOnly(t *testing.T) {
	agent := easyMeshTurnkeyRadioUpdates(true, "agent")
	if _, present := agent["WscConfMode"]; present {
		t.Fatalf("the Agent card profile must not carry WPS keys: %#v", agent)
	}
	if agent["MapMode"] != "1" || agent["SREnable"] != "0;0" || agent["SRMode"] != "0;0" {
		t.Fatalf("the Agent card profile lost its turnkey keys: %#v", agent)
	}
	if controller := easyMeshTurnkeyRadioUpdates(true, "controller"); controller["WscConfMode"] != "7;7" || controller["WscConfStatus"] != "2;2" {
		t.Fatalf("the Controller card profile lost its WPS keys: %#v", controller)
	}
}

// A Mesh needs ONE SSID. wapp runs concurrent WPS: both Backhaul stations of a
// card hunt for a registrar at the same time, and with a different SSID per band
// they find two different registrars and restart forever without ever entering
// JOIN. Both Radios must carry the same identity.
func TestMeshCredentialIsUnifiedAcrossBands(t *testing.T) {
	set := easyMeshUnifiedFronthaulSet(
		easyMeshFronthaulCredential{SSID: "Chase_Test", Passphrase: "client-secret", AuthMode: "WPA2PSK", Encryption: "AES"},
		easyMeshFronthaulCredential{SSID: "Chase_Test_5G", Passphrase: "five-secret", AuthMode: "WPA2PSKWPA3PSK", Encryption: "AES"},
	)
	if set.TwoG.SSID != "Chase_Test" || set.FiveG.SSID != "Chase_Test" {
		t.Fatalf("the Mesh SSID is not unified: %#v", set)
	}
	if set.TwoG.Passphrase != "client-secret" || set.FiveG.Passphrase != "client-secret" {
		t.Fatalf("the Mesh passphrase is not unified: %#v", set)
	}
	// Per-Radio security settings stay untouched; only the identity is shared.
	if set.FiveG.AuthMode != "WPA2PSKWPA3PSK" {
		t.Fatalf("the 5GHz security settings were overwritten: %#v", set)
	}

	// An empty 2.4GHz profile falls back to the 5GHz one rather than yielding a
	// nameless Mesh.
	fallback := easyMeshUnifiedFronthaulSet(
		easyMeshFronthaulCredential{SSID: "  "},
		easyMeshFronthaulCredential{SSID: "Only_5G", Passphrase: "five-secret"},
	)
	if fallback.TwoG.SSID != "Only_5G" || fallback.FiveG.SSID != "Only_5G" {
		t.Fatalf("empty 2.4GHz profile did not fall back: %#v", fallback)
	}
}

// map_ver=R3 makes the Root emit a 271-byte M8 credential this firmware's
// enrollee cannot parse ("unexpected WSC IE Length"), so onboarding completes
// M1..M8 and is then deauthenticated. R2 is what pairs.
func TestMultiAPVersionIsPinnedToR2(t *testing.T) {
	if version := easyMesh1905Updates()["map_ver"]; version != "R2" {
		t.Fatalf("map_ver = %q, want R2", version)
	}
	if easyMesh1905Path != "/etc/map/1905d.cfg" {
		t.Fatalf("unexpected 1905 config path %q", easyMesh1905Path)
	}
	// A unit still on R3 must be reported as out of sync so it gets reconciled.
	if verifyEasyMeshConfigUpdates("map_ver=R3\n", easyMesh1905Updates()) == nil {
		t.Fatal("an R3 unit was accepted as already configured")
	}
	if verifyEasyMeshConfigUpdates("map_ver=R2\n", easyMesh1905Updates()) != nil {
		t.Fatal("an R2 unit was reported as needing reconciliation")
	}
}

// The Backhaul station and the local AP share one DBDC Radio, so they cannot sit
// on different channels. When the two chassis are configured on different
// channels the scan finds the Root and logs "will connect ... on <ch>", the
// Radio snaps back to its own channel, and the pairing fails silently — the Root
// never sees a single WSC frame. The Agent has to follow the Root's channel.
func TestBackhaulChannelIsReadFromTheDriversOwnSelection(t *testing.T) {
	log := strings.Join([]string{
		"[  252.929479] will connect Chase_Test (f2:a8:82:fb:00:a4) on 36",
		"[  313.400750] SCAN DONE, Reset FSM/CNTL IDLE.",
		"[  373.801477] will connect Chase_Test (f2:a8:82:fb:00:a4) on 48",
	}, "\n")
	channel, ok := easyMeshBackhaulChannelFromScan(log)
	if !ok {
		t.Fatal("the Root's channel was not parsed")
	}
	// The most recent scan wins — the Root may have moved.
	if channel != 48 {
		t.Fatalf("channel = %d, want 48", channel)
	}

	if _, ok := easyMeshBackhaulChannelFromScan("SCAN DONE, Reset FSM/CNTL IDLE.\n"); ok {
		t.Fatal("a log with no selection reported a channel")
	}
	if _, ok := easyMeshBackhaulChannelFromScan("will connect Chase_Test (f2:a8:82:fb:00:a4) on notanumber"); ok {
		t.Fatal("a malformed channel was accepted")
	}
}

// Onboarding must not fail over a channel disagreement.
//
// The check that did was wrong twice: its premise was disproved by measurement
// (both bands mismatched and the Backhaul paired and ran anyway), and it read the
// Root's channel out of the kernel ring buffer, where a line minutes old looks
// exactly like a fresh one -- it aborted an onboarding whose WPS exchange had
// completed and whose station was associated.
func TestOnboardingDoesNotFailOverAChannelDisagreement(t *testing.T) {
	onboarding := easyMeshBackhaulWPSEnrolleeCommand("5g")
	if strings.Contains(onboarding, "will connect") {
		t.Fatalf("onboarding still reads the Root's channel out of dmesg: %s", onboarding)
	}
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read easymesh.go: %v", err)
	}
	if strings.Contains(string(source), "easyMeshBackhaulChannelMismatch") {
		t.Fatal("the channel mismatch abort is back; a mismatch does not stop a Backhaul from pairing")
	}
}

func TestOnboardingArmsWPSExactlyOnce(t *testing.T) {
	onboarding := easyMeshBackhaulWPSEnrolleeCommand("5g")
	if !strings.Contains(onboarding, "WscGetConf=1") {
		t.Fatalf("the enrollee no longer arms WPS: %s", onboarding)
	}
	if strings.Contains(onboarding, "WscStop=1") {
		t.Fatalf("the enrollee must not stop the session it just armed: %s", onboarding)
	}
}

// Re-arming the registrar tears down whatever is already associated to the
// Backhaul BSS, and the 1905 topology only learns the Agent seconds after it
// associates. The refresh therefore has to consult the Radio, not just the
// topology, or it kills the pairing it exists to protect.
//
// It compares the station COUNT to the count when the window opened. Asking only
// "is anything associated" was permanently true on a chassis that already had a
// Mesh, so a second Agent could never get its window refreshed.
func TestRegistrarRefreshProtectsPairingsWithoutBlockingASecondAgent(t *testing.T) {
	// A fresh Controller with nothing associated: keep the window alive.
	if !easyMeshOnboardingWindowMayRearm("", 0, 0) {
		t.Fatal("an idle window was not refreshed")
	}
	// A Mesh already carrying one Agent: adding another must still be possible.
	if !easyMeshOnboardingWindowMayRearm("", 1, 1) {
		t.Fatal("an existing Agent stopped a second one from being onboarded")
	}
	// Something new associated but has not reached the topology yet.
	if easyMeshOnboardingWindowMayRearm("", 1, 2) {
		t.Fatal("re-arming tore down a pairing that had already associated")
	}
	// The topology has already named a candidate.
	if easyMeshOnboardingWindowMayRearm("de:84:03:11:57:80", 0, 0) {
		t.Fatal("re-arming tore down a candidate the topology had already seen")
	}
	// An unreadable count must never be read as "nothing is there".
	if easyMeshOnboardingWindowMayRearm("", 1, -1) || easyMeshOnboardingWindowMayRearm("", -1, 1) {
		t.Fatal("a failed station read was treated as an idle Radio")
	}
}

// A failed onboarding must leave a usable device. `wifi reload` alone does not:
// during a rollback the Mesh bridges are still being torn down, every
// `brctl addif br-lan <radio>` fails with "Resource busy", and the radios end up
// in no bridge at all — clients associate to a WiFi that carries nothing and the
// portal becomes unreachable.
func TestRollbackReattachesRadiosToTheClientBridge(t *testing.T) {
	command := easyMeshReattachRadiosCommand()
	for _, expected := range []string{
		"brctl delif",                    // detach from any foreign bridge first
		"/sys/class/net/br-lan/brif/ra0", // verify, do not assume
		"/sys/class/net/br-lan/brif/rax0",
		"/sbin/wifi reload",
	} {
		if !strings.Contains(command, expected) {
			t.Fatalf("radio reattach does not contain %q: %s", expected, command)
		}
	}

	// The rollback path (resetTurnkey) must actually run it.
	worker := easyMeshRestoreWorker(true, false)
	if !strings.Contains(worker, "lrap_reattach_radios") {
		t.Fatal("the Turnkey restore does not reattach the radios")
	}
	// The reattach also appears earlier, in the guarded client-bridge repair --
	// ifdown detaches the radios too. What matters here is that the LAST one runs
	// after the Turnkey teardown, which is the step that detaches them for good.
	if strings.LastIndex(worker, "lrap_reattach_radios") < strings.Index(worker, "EasyMesh_openwrt.sh") {
		t.Fatal("the radios are reattached before the Turnkey teardown that detaches them")
	}
}

// The restore worker is assembled from several multi-line shell blocks. Joining
// a newline-terminated block with "; " puts a bare ";" at the start of a line,
// which busybox sh rejects with "syntax error: unexpected ;" — and because the
// worker runs detached, that only shows up as a failed rollback on a live
// device. Guard the shape here instead.
func TestRestoreWorkerIsWellFormedShell(t *testing.T) {
	for _, worker := range []string{
		easyMeshRestoreWorker(true, false),
		easyMeshRestoreWorker(false, false),
		easyMeshRestoreWorker(true, true),
	} {
		for _, line := range strings.Split(worker, "\n") {
			if strings.HasPrefix(strings.TrimLeft(line, " \t"), ";") {
				t.Fatalf("restore worker has a line starting with %q: %s", ";", line)
			}
		}
	}
}

// Antennas must never be able to block a Leave. They are plain client APs and
// carry nothing the Mesh depends on, but a chassis with none attached — or with
// one merely unreachable at that moment — used to be refused, stranding the AC
// in a half-torn Mesh with no way out through the product.
func TestLeaveIsNotBlockedByUnreachableAntennas(t *testing.T) {
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	body := string(source)
	start := strings.Index(body, "func validatePreEasyMeshBackups")
	if start < 0 {
		t.Fatal("validatePreEasyMeshBackups not found")
	}
	end := strings.Index(body[start:], "\nfunc ")
	if end < 0 {
		t.Fatal("could not delimit validatePreEasyMeshBackups")
	}
	fn := body[start : start+end]
	if strings.Contains(fn, "refusing to restore only the AC") {
		t.Fatal("a chassis with no reachable Antennas is still refused a Leave")
	}
	// The AC's own snapshot is still the invariant that makes recovery safe.
	if !strings.Contains(fn, "Controller pre-Mesh snapshot is incomplete") {
		t.Fatal("the AC's own snapshot is no longer validated")
	}
}

// In the AC-to-AC layout the Agent chassis IS the wireless device — there is no
// separate downstream "main module" 1905 device to key the DHCP lease on — and
// its single BSS carries clients AND the Backhaul, which the driver reports as
// BACKHAUL=1 FRONTHAUL=0. Both facts used to make a perfectly healthy Agent read
// as "Management: waiting for an address / Fronthaul is not active".
func TestSingleBSSAgentReportsItsAddressAndClientCoverage(t *testing.T) {
	originalReachable := easyMeshManagementReachable
	originalBelongs := easyMeshLeaseBelongsToChassis
	t.Cleanup(func() {
		easyMeshManagementReachable = originalReachable
		easyMeshLeaseBelongsToChassis = originalBelongs
	})
	easyMeshManagementReachable = func(string) bool { return true }
	// A lease is only attributed to a chassis that identifies itself as its
	// holder; here it does.
	easyMeshLeaseBelongsToChassis = func(string, string) bool { return true }

	topology := `{"topology information":[
		{"AL MAC":"f0:a8:82:fb:00:a4","Distance from controller":"0","BH Info":[]},
		{"AL MAC":"dc:84:03:01:57:80","Distance from controller":"1","BH Info":[{"Backhaul Medium Type":"5G","RSSI":"-71"}],"Radio Info":[{"band":"5G","BSSINFO":[{"SSID":"Chase_Test","BACKHAUL":"1","FRONTHAUL":"0"}]}]}
	]}`
	nodes := easyMeshRemoteNodesFromTopology(topology, map[string]string{
		"dc:84:03:01:57:80": "10.10.18.127",
	})
	if len(nodes) != 1 {
		t.Fatalf("remote nodes = %#v, want one Agent", nodes)
	}
	node := nodes[0]
	if node.ManagementIP != "10.10.18.127" {
		t.Fatalf("the Agent's own AL MAC did not resolve its lease: %#v", node)
	}
	if !node.FronthaulReady || len(node.FronthaulSSIDs) != 1 || node.FronthaulSSIDs[0] != "Chase_Test" {
		t.Fatalf("the combined single BSS was not counted as client coverage: %#v", node)
	}
}

// A Radio that really does publish a separate Backhaul-only BSS must not have it
// counted as client coverage.
func TestDedicatedBackhaulBSSIsNotClientCoverage(t *testing.T) {
	topology := `{"topology information":[
		{"AL MAC":"f0:a8:82:fb:00:a4","Distance from controller":"0","BH Info":[]},
		{"AL MAC":"f0:a8:82:fb:00:f0","Distance from controller":"1","BH Info":[{"Backhaul Medium Type":"5G","RSSI":"-60"}],"Radio Info":[{"band":"5G","BSSINFO":[{"SSID":"Multi-AP-1","BACKHAUL":"1","FRONTHAUL":"0"},{"SSID":"Chase_Test_5G","BACKHAUL":"0","FRONTHAUL":"1"}]}]}
	]}`
	nodes := easyMeshRemoteNodesFromTopology(topology, nil)
	if len(nodes) != 1 {
		t.Fatalf("remote nodes = %#v", nodes)
	}
	if got := nodes[0].FronthaulSSIDs; len(got) != 1 || got[0] != "Chase_Test_5G" {
		t.Fatalf("the dedicated Backhaul BSS leaked into client coverage: %#v", got)
	}
}

// The shape actually measured on the pair of chassis: the Agent's 1905 AL-MAC is
// the 5G Radio's address while its DHCP lease is held by the client bridge, and
// the firmware reports BACKHAUL=0 FRONTHAUL=0 on every BSS — the Controller's own
// included. The card must still show the Agent's real address and the SSID it is
// really broadcasting.
func TestAgentCardResolvesManagementWhenALMACDiffersFromLeaseMAC(t *testing.T) {
	topology := `{"topology information":[
		{"AL MAC":"f0:a8:82:fb:00:a4","Distance from controller":"0","BH Info":[]},
		{"AL MAC":"de:84:03:11:57:80","Distance from controller":"1","BH Info":[{"Backhaul Medium Type":"5G","RSSI":"-72"}],"Radio Info":[
			{"band":"5G","BSSINFO":[{"BSSID":"de:84:03:11:57:80","SSID":"Chase_Test","BACKHAUL":"0","FRONTHAUL":"0"}]},
			{"band":"2.4G","BSSINFO":[{"BSSID":"dc:84:03:01:57:80","SSID":"Chase_Test","BACKHAUL":"0","FRONTHAUL":"0"}]}
		]}
	]}`
	// The lease is under the bridge address, which the AL-MAC lookup can never hit.
	nodes := easyMeshRemoteNodesFromTopologyWithManagement(topology, nil,
		map[string]easyMeshManagementNode{
			"de:84:03:11:57:80": {IP: "10.10.18.127", NodeID: "dc:84:03:01:57:80"},
		})
	if len(nodes) != 1 {
		t.Fatalf("remote nodes = %#v, want one Agent", nodes)
	}
	node := nodes[0]
	if node.ManagementIP != "10.10.18.127" || !node.ManagementOnline {
		t.Fatalf("a reachable Agent still reported no address: %#v", node)
	}
	if node.MainMAC != "dc:84:03:01:57:80" {
		t.Fatalf("main MAC = %q, want the bridge address the Agent reported", node.MainMAC)
	}
	if !node.FronthaulReady || len(node.FronthaulSSIDs) != 1 || node.FronthaulSSIDs[0] != "Chase_Test" {
		t.Fatalf("client coverage was lost to the all-zero BSS flags: %#v", node)
	}
}

// The Mesh identity must not be the client SSID.
//
// The Antennas serve the clients and broadcast the client SSID, so sharing it
// made them valid targets for an Agent's Backhaul station: measured on the pair,
// the Agent paired with the Root's main module over WPS and then came up
// associated to the Root's Antenna instead, which is an ordinary client
// association -- the Multi-AP topology stayed empty and the Root reported "no
// Mesh Agent joined".
func TestBackhaulSSIDIsNeverAnAntennaSSID(t *testing.T) {
	for _, nodeID := range []string{"F0:A8:82:FB:00:A4", "dc:84:03:01:57:80"} {
		ssid := easyMeshBackhaulSSIDForNode(nodeID)
		if !strings.HasPrefix(ssid, "Roobuck-BH-") {
			t.Fatalf("the Backhaul SSID is not recognisable as one: %s", ssid)
		}
		if strings.ContainsAny(ssid, ":") || len(ssid) > 32 {
			t.Fatalf("the Backhaul SSID is not a usable SSID: %s", ssid)
		}
	}
	// Two chassis in radio range must never be the same network.
	if easyMeshBackhaulSSIDForNode("F0:A8:82:FB:00:A4") == easyMeshBackhaulSSIDForNode("dc:84:03:01:57:80") {
		t.Fatal("two different chassis produced the same Backhaul SSID")
	}
	// A chassis whose identity cannot be read still gets a usable name.
	if got := easyMeshBackhaulSSIDForNode("UNKNOWN"); got != "Roobuck-BH-000000" {
		t.Fatalf("an unreadable node id produced %q", got)
	}
}

// The passphrase is written into MediaTek .dat profiles and passed through shell
// commands, and punctuation has corrupted both of those before.
func TestGeneratedBackhaulPassphraseIsSafeForTheDriverAndTheShell(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		passphrase, err := easyMeshGeneratedPassphrase()
		if err != nil {
			t.Fatalf("generating a passphrase failed: %v", err)
		}
		if len(passphrase) < 8 || len(passphrase) > 63 {
			t.Fatalf("passphrase length %d is not a valid WPA passphrase", len(passphrase))
		}
		for _, r := range passphrase {
			isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
			if !isAlnum {
				t.Fatalf("passphrase contains %q, which the .dat and shell paths cannot carry safely: %s", r, passphrase)
			}
		}
		if seen[passphrase] {
			t.Fatal("the same passphrase was generated twice")
		}
		seen[passphrase] = true
	}
}

// A second Agent must be onboardable into a Mesh that is already running, and
// the Agents already in it must not be mistaken for the one being added.
//
// The window used to accept any selected-band node in the topology. With one
// Agent already joined that made the next onboarding report success immediately,
// on the strength of the Agent that was already there -- so the operator could
// not tell whether the new one had joined at all.
func TestOnlyANewAgentFinishesAnOnboardingWindow(t *testing.T) {
	joined := EasyMeshRemoteNode{ALID: "de:84:03:11:57:80", BackhaulMedium: "5G"}
	arriving := EasyMeshRemoteNode{ALID: "de:84:03:11:57:81", BackhaulMedium: "5G"}
	otherBand := EasyMeshRemoteNode{ALID: "de:84:03:11:57:82", BackhaulMedium: "2.4G"}
	baseline := map[string]bool{joined.ALID: true}

	if got := easyMeshOnboardingNodeVerdict(joined, baseline, "5g"); got != easyMeshOnboardingNodeAlreadyJoined {
		t.Fatalf("an Agent already in the Mesh was treated as the one being onboarded: %v", got)
	}
	if got := easyMeshOnboardingNodeVerdict(arriving, baseline, "5g"); got != easyMeshOnboardingNodeCandidate {
		t.Fatalf("the arriving Agent was not accepted: %v", got)
	}
	if got := easyMeshOnboardingNodeVerdict(otherBand, baseline, "5g"); got != easyMeshOnboardingNodeWrongBand {
		t.Fatalf("an Agent on the unselected band was accepted: %v", got)
	}
	// A first onboarding has an empty baseline and must still work.
	if got := easyMeshOnboardingNodeVerdict(arriving, map[string]bool{}, "5g"); got != easyMeshOnboardingNodeCandidate {
		t.Fatalf("the first Agent was not accepted on an empty baseline: %v", got)
	}
}

// Extending the Mesh a hop at a time means an Agent hosts the next Agent's join.
// Only an Agent that has finished joining can: its credential is the Root's,
// received when it onboarded, and arming WPS on its Radio any earlier would take
// its own pairing apart.
func TestOnlyAJoinedAgentCanHostTheNextHop(t *testing.T) {
	joined := EasyMeshConfig{Role: "agent", Enabled: true}
	if err := easyMeshMayAcceptDownstream(joined, true); err != nil {
		t.Fatalf("a joined Agent was refused: %v", err)
	}

	if err := easyMeshMayAcceptDownstream(joined, false); err == nil {
		t.Fatal("an Agent that had not finished joining was allowed to host a hop")
	} else if !strings.Contains(err.Error(), "finished joining") {
		t.Fatalf("the refusal does not say what to wait for: %v", err)
	}

	for _, cfg := range []EasyMeshConfig{
		{Role: "agent", Enabled: false},
		{Role: "standalone"},
	} {
		if err := easyMeshMayAcceptDownstream(cfg, true); err == nil {
			t.Fatalf("%+v was allowed to host a hop", cfg)
		}
	}

	// The Root has its own window; pointing at it beats a generic refusal.
	err := easyMeshMayAcceptDownstream(EasyMeshConfig{Role: "controller", Enabled: true}, true)
	if err == nil {
		t.Fatal("the Root was allowed to use the Agent action")
	}
	if !strings.Contains(err.Error(), "Open wireless onboarding window") {
		t.Fatalf("the Root was not pointed at its own action: %v", err)
	}
}

// A joined Agent must be reachable in the topology whatever its DHCP lease calls
// it. Measured on the live three-node Mesh: both Agents had
// network.lan.hostname=RoobuckAC, but one lease carried the hostname and the
// other carried "*", and the Root drew that second Agent — reachable, healthy,
// correctly reporting its AL-MAC — as having no management address at all.
func TestAnAgentIsFoundEvenWhenItsLeaseHasNoHostname(t *testing.T) {
	const topology = `{"topology information":[
{"AL MAC":"f2:a8:82:fb:00:a4","Device role":"01","Radio Info":[
 {"band":"5G","BSSINFO":[{"BSSID":"f2:a8:82:fb:00:a4","SSID":"Roobuck-BH-FB00A4"}]},
 {"band":"2G","BSSINFO":[{"BSSID":"f0:a8:82:fb:00:a4","SSID":"Roobuck-BH-FB00A4"}]}]},
{"AL MAC":"f2:a8:82:fb:01:1c","Device role":"02","Radio Info":[
 {"band":"5G","BSSINFO":[{"BSSID":"f2:a8:82:fb:01:1c","SSID":"Roobuck-BH-FB00A4"}]},
 {"band":"2G","BSSINFO":[{"BSSID":"f0:a8:82:fb:01:1c","SSID":"Roobuck-BH-FB00A4"}]}]}]}`

	macs := easyMeshChassisMACsFromTopology(topology)
	// The Agent's client bridge is pinned to its 2.4GHz Radio, so that is the
	// address its Root-issued lease is held under.
	if !macs["f0:a8:82:fb:01:1c"] {
		t.Fatalf("the Agent's Radio MAC is not recognised as a chassis: %v", macs)
	}
	if !macs["f2:a8:82:fb:01:1c"] {
		t.Fatal("the Agent's AL-MAC is not recognised as a chassis")
	}
	// A client that happens to hold a lease is not a chassis.
	if macs["02:5e:9a:1f:09:51"] {
		t.Fatal("a MAC absent from the topology was treated as a chassis")
	}
	if got := easyMeshChassisMACsFromTopology("not json"); len(got) != 0 {
		t.Fatalf("unparseable topology produced chassis MACs: %v", got)
	}
}

// The lease filter decides who is asked to identify itself. It must not turn an
// Agent away for the hostname its DHCP client happened to send.
func TestTheManagementLeaseFilterDoesNotRelyOnTheHostname(t *testing.T) {
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read easymesh.go: %v", err)
	}
	body := string(source)
	if strings.Contains(body, `!strings.EqualFold(fields[3], "RoobuckAC") || net.ParseIP`) {
		t.Fatal("the hostname is a hard requirement again; an Agent whose lease has no hostname disappears from management")
	}
	if !strings.Contains(body, `!chassisMACs[strings.ToLower(fields[1])]`) {
		t.Fatal("the lease filter no longer accepts a MAC the Mesh topology attributes to a chassis")
	}
	// Widening the filter is only safe because identity is still verified.
	if !strings.Contains(body, "easyMeshManagementIdentityAt(ip)") {
		t.Fatal("a probed lease is no longer asked to identify itself")
	}
}

// AutoBHSwitching moves the Backhaul between bands whenever mapd prefers the
// other one, including in the middle of a wait that runs for up to two minutes.
// Following the link is what makes the wait correct; watching only the band it
// started on fails an Agent whose Backhaul never went down.
func TestTheBackhaulWaitFollowsTheBandMapdMovesItTo(t *testing.T) {
	original := easyMeshExecLocal
	t.Cleanup(func() { easyMeshExecLocal = original })

	// The link starts on 5GHz and mapd moves it to 2.4GHz after the third sample.
	samples := 0
	movedTo24 := false
	easyMeshExecLocal = func(command string) (string, error) {
		switch {
		case strings.Contains(command, "bh_conn_status"):
			samples++
			if samples > 3 {
				movedTo24 = true
			}
			return "backhaul connection status 1", nil
		case strings.Contains(command, "iwconfig apclix0"): // 5GHz
			if movedTo24 {
				return `apclix0    Access Point: Not-Associated`, nil
			}
			return `apclix0    Access Point: F2:A8:82:FB:00:A4`, nil
		case strings.Contains(command, "iwconfig apcli0"): // 2.4GHz
			if movedTo24 {
				return `apcli0    Access Point: F0:A8:82:FB:00:A4`, nil
			}
			return `apcli0    Access Point: Not-Associated`, nil
		}
		return "", nil
	}

	if err := waitForEasyMeshBackhaulStable("5g", 5*time.Second, 30*time.Second); err != nil {
		t.Fatalf("a Backhaul that mapd moved to the other band was reported unstable: %v", err)
	}
	if !movedTo24 {
		t.Fatal("the test never exercised the band move")
	}
}

// When the Backhaul really is down, the failure has to say what was seen. The
// old message named only the selected band and sent a real investigation after
// a band that had nothing to do with the cause.
func TestTheBackhaulFailureSaysWhatItActuallySaw(t *testing.T) {
	original := easyMeshExecLocal
	t.Cleanup(func() { easyMeshExecLocal = original })

	// Associated on 2.4GHz, but the engine never reports the Backhaul connected.
	easyMeshExecLocal = func(command string) (string, error) {
		switch {
		case strings.Contains(command, "bh_conn_status"):
			return "backhaul connection status 0", nil
		case strings.Contains(command, "iwconfig apcli0"):
			return `apcli0    Access Point: F0:A8:82:FB:00:A4`, nil
		}
		return `apclix0    Access Point: Not-Associated`, nil
	}

	err := waitForEasyMeshBackhaulStable("5g", 2*time.Second, 3*time.Second)
	if err == nil {
		t.Fatal("a Backhaul the engine never reported connected was accepted as stable")
	}
	message := err.Error()
	if strings.Contains(message, "selected") {
		t.Fatalf("the failure still blames the selected band: %v", err)
	}
	if !strings.Contains(message, "2.4GHz") {
		t.Fatalf("the failure does not name the band the link was last seen on: %v", err)
	}
	if !strings.Contains(message, "backhaul connection status 0") {
		t.Fatalf("the failure does not quote what the Mesh engine reported: %v", err)
	}
}

// A pairing window lives in a goroutine, so a restart of the service or a reboot
// of the chassis disarms the registrar and leaves the joining device pressing
// against a door nobody is holding. Nothing used to say so: measured on the live
// Mesh, the Root restarted seconds after opening a window and the Agent reported
// only that its Backhaul had not stayed up, which named the wrong cause.
func TestARestartIsReportedAsKillingAnOpenOnboardingWindow(t *testing.T) {
	now := time.Now()

	if !easyMeshOnboardingWindowInterrupted(now.Add(-30*time.Second).Unix(), now) {
		t.Fatal("a window opened 30s before the restart was not reported as interrupted")
	}
	// A window that had already expired on its own is not news.
	if easyMeshOnboardingWindowInterrupted(now.Add(-2*easyMeshOnboardingWindow).Unix(), now) {
		t.Fatal("an expired window was reported as interrupted by the restart")
	}
	if easyMeshOnboardingWindowInterrupted(0, now) {
		t.Fatal("a device that never opened a window reported an interrupted one")
	}
	// A clock that moved backwards must not manufacture a report.
	if easyMeshOnboardingWindowInterrupted(now.Add(time.Hour).Unix(), now) {
		t.Fatal("a window stamped in the future was reported as interrupted")
	}
}

// A chain gives every Agent a downstream 1905 device whose upstream is itself:
// the next Agent. That is not this Agent's own main module, and adopting it
// hands this Agent its neighbour's management address.
//
// Measured the first time a real two-hop chain existed: the Root drew both
// Agents at the second Agent's address, so the middle of the chain was
// unreachable from the page that claimed to reach it.
func TestAnAgentDoesNotInheritTheNextHopsManagementAddress(t *testing.T) {
	// Root -> Agent1 (2.4GHz) -> Agent2 (5GHz), as measured on the live Mesh.
	const chain = `{"topology information":[
{"AL MAC":"f2:a8:82:fb:00:a4","Device role":"01","Distance from controller":"0","BH Info":[]},
{"AL MAC":"de:84:03:11:57:80","Device role":"02","Distance from controller":"1","Upstream 1905 device":"f2:a8:82:fb:00:a4",
 "BH Info":[{"neighbor almac addr":"f2:a8:82:fb:00:a4","Backhaul Medium Type":"2.4G","RSSI":"-46"}]},
{"AL MAC":"f2:a8:82:fb:01:1c","Device role":"02","Distance from controller":"2","Upstream 1905 device":"de:84:03:11:57:80",
 "BH Info":[{"neighbor almac addr":"de:84:03:11:57:80","Backhaul Medium Type":"5G","RSSI":"-62"}]}]}`

	nodes := easyMeshRemoteNodesFromTopologyWithManagement(chain, nil, map[string]easyMeshManagementNode{
		"de:84:03:11:57:80": {IP: "10.10.18.127"},
		"f2:a8:82:fb:01:1c": {IP: "10.10.18.100"},
	})
	if len(nodes) != 2 {
		t.Fatalf("remote nodes = %#v, want both Agents of the chain", nodes)
	}
	byALID := map[string]EasyMeshRemoteNode{}
	for _, node := range nodes {
		byALID[node.ALID] = node
	}
	if got := byALID["de:84:03:11:57:80"].ManagementIP; got != "10.10.18.127" {
		t.Fatalf("the first hop is reported at %q, want its own address 10.10.18.127", got)
	}
	if got := byALID["f2:a8:82:fb:01:1c"].ManagementIP; got != "10.10.18.100" {
		t.Fatalf("the second hop is reported at %q, want its own address 10.10.18.100", got)
	}
	if got := byALID["f2:a8:82:fb:01:1c"].Distance; got != "2" {
		t.Fatalf("the second hop is at distance %q, want 2", got)
	}
	if got := byALID["f2:a8:82:fb:01:1c"].UpstreamALID; got != "de:84:03:11:57:80" {
		t.Fatalf("the second hop's upstream is %q, want the first hop", got)
	}
}

// The wired case is what the rule is for: a chassis whose main module hangs off
// its wireless half over Ethernet is still one device with one address.
func TestOnlyAWiredNeighbourCountsAsTheSameChassis(t *testing.T) {
	wired := easyMeshTopologyDevice{ALMAC: "dc:84:03:01:57:80"}
	wired.BackhaulInfo = append(wired.BackhaulInfo, struct {
		NeighborAL string `json:"neighbor almac addr"`
		Medium     string `json:"Backhaul Medium Type"`
		RSSI       string `json:"RSSI"`
	}{NeighborAL: "f0:a8:82:fb:00:f0", Medium: "Ethernet"})
	if !easyMeshDeviceReachesNeighbourOverWire(wired, "f0:a8:82:fb:00:f0") {
		t.Fatal("a main module cabled to its wireless half was not treated as the same chassis")
	}

	wireless := easyMeshTopologyDevice{ALMAC: "f2:a8:82:fb:01:1c"}
	wireless.BackhaulInfo = append(wireless.BackhaulInfo, struct {
		NeighborAL string `json:"neighbor almac addr"`
		Medium     string `json:"Backhaul Medium Type"`
		RSSI       string `json:"RSSI"`
	}{NeighborAL: "de:84:03:11:57:80", Medium: "5G"})
	if easyMeshDeviceReachesNeighbourOverWire(wireless, "de:84:03:11:57:80") {
		t.Fatal("the next hop of a chain was treated as part of the upstream chassis")
	}

	// Nothing described: say no rather than guess.
	if easyMeshDeviceReachesNeighbourOverWire(easyMeshTopologyDevice{}, "de:84:03:11:57:80") {
		t.Fatal("a device describing no link at all was treated as the same chassis")
	}
}

// The Agent hosting a pairing window and the Agent joining through it have to
// pick the same Radio, and the only thing they can both know without asking is
// the band the Mesh selected. The host must NOT follow its own uplink.
//
// Measured on the live three-node Mesh: mapd had moved the hosting Agent's
// uplink to 2.4GHz, so the window opened there while the joining Agent — which
// arms the band its own configuration selects — scanned 5GHz. The joining Agent
// never attempted a connection at all (not one "will connect" line in a dmesg
// buffer covering its whole uptime) and the window closed five minutes later
// reporting that nobody came.
func TestADownstreamWindowOpensOnTheSelectedBandNotTheUplinksBand(t *testing.T) {
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read easymesh.go: %v", err)
	}
	body := string(source)
	start := strings.Index(body, "func acceptDownstreamMeshNode()")
	if start < 0 {
		t.Fatal("acceptDownstreamMeshNode is gone")
	}
	accept := body[start:]
	if end := strings.Index(accept, "\nfunc "); end > 0 {
		accept = accept[:end]
	}

	if !strings.Contains(accept, "band := cfg.BackhaulBand") {
		t.Fatal("the window band no longer comes from the Mesh's selected band")
	}
	// The uplink band may be checked, but its value must not be used: binding it
	// to a name is how it came to drive the window in the first place.
	if strings.Contains(accept, "band, _, bandErr := easyMeshActiveBackhaulBandAssociated") {
		t.Fatal("the window band follows this Agent's own uplink again")
	}
	// The precondition itself has to stay: an Agent whose Backhaul is down has no
	// Mesh credential to hand on.
	if !strings.Contains(accept, "easyMeshActiveBackhaulBandAssociated(cfg.BackhaulBand)") {
		t.Fatal("an Agent with no Backhaul of its own can now host a window")
	}
}

// Both bands must resolve to their own BSS, or the window and the station that
// answers it end up on different Radios.
func TestTheWindowAndTheEnrolleeAgreePerBand(t *testing.T) {
	for _, band := range []string{"2g", "5g"} {
		bss := easyMeshBackhaulBSSInterface(band)
		sta := easyMeshBackhaulSTAInterface(band)
		registrar := easyMeshBackhaulWPSRegistrarCommand(band)
		enrollee := easyMeshBackhaulWPSEnrolleeCommand(band)

		if !strings.Contains(registrar, bss) {
			t.Fatalf("the %s registrar does not target %s: %s", band, bss, registrar)
		}
		if !strings.Contains(enrollee, sta) {
			t.Fatalf("the %s enrollee does not target %s: %s", band, sta, enrollee)
		}
		other := easyMeshOtherBand(band)
		if bss == easyMeshBackhaulBSSInterface(other) || sta == easyMeshBackhaulSTAInterface(other) {
			t.Fatalf("%s and %s share an interface", band, other)
		}
	}
}

// The Backhaul band is not an operator setting. Both sides of a pairing have to
// agree on one Radio, and arming both is not an option: WPS PBC tolerates one
// PBC-active AP in range, and measured on the live Mesh, arming both stations
// produced no connection attempt at all while arming one paired immediately in
// the same window. Two chassis set differently simply could not pair.
func TestThePairingBandIsNotSomethingAnOperatorCanChoose(t *testing.T) {
	if easyMeshPairingBand != "5g" {
		t.Fatalf("pairing band = %q; the factory images prefer 5GHz and both sides must agree", easyMeshPairingBand)
	}

	// Whatever a page sends, the saved band is the product's.
	for _, requested := range []string{"2g", "5g", "", "garbage"} {
		cfg := EasyMeshConfig{Role: "standalone", BackhaulBand: "2g"}
		if err := normalizeAndValidateEasyMeshConfig(&cfg, easyMeshRequest{Role: "agent", BackhaulBand: requested}); err != nil {
			t.Fatalf("a request carrying band %q was refused: %v", requested, err)
		}
		if cfg.BackhaulBand != easyMeshPairingBand {
			t.Fatalf("band %q was saved as %q, want %q", requested, cfg.BackhaulBand, easyMeshPairingBand)
		}
	}

	// A role is still validated -- dropping the band must not drop that.
	cfg := EasyMeshConfig{}
	if err := normalizeAndValidateEasyMeshConfig(&cfg, easyMeshRequest{Role: "nonsense"}); err == nil {
		t.Fatal("an invalid role was accepted")
	}
}

// A unit configured by an older build carries the other band on disk. It must
// not be able to keep that unit from pairing with the rest of the Mesh.
func TestAStoredBandFromAnOlderBuildIsCorrectedOnLoad(t *testing.T) {
	original := easyMeshStatePath
	easyMeshStatePath = t.TempDir() + "/easymesh.json"
	t.Cleanup(func() { easyMeshStatePath = original })

	stored := `{"version":1,"role":"agent","backhaul_band":"2g","enabled":true}`
	if err := os.WriteFile(easyMeshStatePath, []byte(stored), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg := loadEasyMeshConfig()
	if cfg.BackhaulBand != easyMeshPairingBand {
		t.Fatalf("stored band survived the load as %q, want %q", cfg.BackhaulBand, easyMeshPairingBand)
	}
	if cfg.Role != "agent" || !cfg.Enabled {
		t.Fatalf("correcting the band disturbed the rest of the config: %+v", cfg)
	}
}

// An Agent must not fall out of management when its lease lapses. The Root hands
// out twelve-hour leases and the handoff takes its address with a one-shot
// udhcpc, so twelve hours after joining, an Agent that is still associated,
// still answering and still in the 1905 topology had no entry on the Root at
// all — no Antenna list, no link to its page, and a Leave that skipped it
// without counting it as unreachable.
func TestAnAgentStaysManageableAfterItsLeaseLapses(t *testing.T) {
	// The Agent's client bridge is pinned to its 2.4GHz Radio, so that is the MAC
	// both the lease and the neighbour entry are held under.
	chassisMACs := map[string]bool{
		"dc:84:03:01:57:80": true, // the Agent
		"f0:a8:82:fb:00:a4": true, // the Root itself
	}
	// Exactly what the Root looked like: the Agent's lease gone, its neighbour
	// entry still there and STALE.
	const leases = "1789125973 f4:3b:d8:7f:cc:40 10.10.18.249 DESKTOP-KC17O22 *\n" +
		"1789108408 f0:a8:82:fb:01:1c 10.10.18.101 * *\n"
	const neighbours = "10.10.18.249 dev br-lan lladdr f4:3b:d8:7f:cc:40 REACHABLE\n" +
		"10.10.18.127 dev br-lan lladdr dc:84:03:01:57:80 used 0/0/0 probes 1 STALE\n"

	got := easyMeshManagementCandidates(leases, neighbours, chassisMACs)
	found := false
	for _, ip := range got {
		if ip == "10.10.18.127" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the Agent's address was not a candidate: %v", got)
	}
	// A client that holds a lease is not a chassis and must not be probed from
	// the neighbour cache either.
	for _, ip := range got {
		if ip == "10.10.18.249" && !chassisMACs["f4:3b:d8:7f:cc:40"] {
			// It IS in the lease file, but with a hostname that is not RoobuckAC
			// and a MAC the topology does not know, so it must have been skipped.
			t.Fatalf("an ordinary client was picked up as a Mesh chassis: %v", got)
		}
	}
}

// A lease and a neighbour entry can both name the same chassis. The lease is the
// address the Root issued on purpose, so it is asked first and the address is
// only offered once.
func TestALeaseIsPreferredOverTheNeighbourCacheAndNeitherIsAskedTwice(t *testing.T) {
	chassisMACs := map[string]bool{"dc:84:03:01:57:80": true}
	const leases = "1 dc:84:03:01:57:80 10.10.18.127 RoobuckAC *\n"
	const neighbours = "10.10.18.127 dev br-lan lladdr dc:84:03:01:57:80 REACHABLE\n"

	got := easyMeshManagementCandidates(leases, neighbours, chassisMACs)
	if len(got) != 1 || got[0] != "10.10.18.127" {
		t.Fatalf("candidates = %v, want the address once", got)
	}
}

// Entries the kernel has no MAC for carry nothing to match a chassis on.
func TestNeighboursWithoutAnAddressAreIgnored(t *testing.T) {
	const raw = "10.10.18.50 dev br-lan  FAILED\n" +
		"10.10.18.51 dev br-lan  INCOMPLETE\n" +
		"fe80::1 dev br-lan lladdr dc:84:03:01:57:80 STALE\n" +
		"10.10.18.127 dev br-lan lladdr DC:84:03:01:57:80 used 0/0/0 probes 1 STALE\n"

	got := easyMeshNeighbourAddresses(raw)
	if len(got) != 1 {
		t.Fatalf("neighbour addresses = %v, want only the IPv4 entry that has a MAC", got)
	}
	// Matching is done in lower case, the way the topology reports BSSIDs.
	if got["dc:84:03:01:57:80"] != "10.10.18.127" {
		t.Fatalf("neighbour addresses = %v, want the MAC lower-cased and mapped to its IPv4", got)
	}
}

// runAgentHandoffWorker runs the real handoff worker in a shell against stubs.
// The Root offers the servers in offered; resolvAuto is what netifd wrote. It
// returns the DNS servers dnsmasq is left with and how often it was restarted.
func runAgentHandoffWorker(t *testing.T, offered, resolvAuto, existing string) (string, int) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh to run the worker")
	}
	dir := filepath.ToSlash(t.TempDir())
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("servers", existing)
	write("restarts", "")
	write("tmp/resolv.conf.d/resolv.conf.auto", resolvAuto)
	write("bin/sleep", "#!/bin/sh\nexit 0\n")
	write("bin/uci", `#!/bin/sh
case "$*" in
	*"get dhcp.@dnsmasq[0].server") cat "$D/servers";;
	"add_list dhcp.@dnsmasq[0].server="*) echo "$(cat "$D/servers") ${2#*=}" >"$D/servers";;
esac
exit 0
`)
	write("bin/ip", `#!/bin/sh
case "$*" in
	*addr*) if [ -f "$D/leased" ]; then echo "    inet 10.10.18.153/24 scope global br-lan"; else echo "    inet 10.10.18.1/24 scope global br-lan"; fi;;
	*route*) echo "default via 10.10.18.1 ";;
esac
`)
	// Like the real one: runs the script it was given, or the default script.
	write("bin/udhcpc", `#!/bin/sh
script=$D/default.script
while [ $# -gt 0 ]; do [ "$1" = -s ] && script=$2; shift; done
export dns="$OFFERED"
sh "$script" deconfig
sh "$script" bound
`)
	write("default.script", "#!/bin/sh\n[ \"$1\" = bound ] && touch \"$D/leased\"\nexit 0\n")
	write("dnsmasq", "#!/bin/sh\necho \"$1\" >>\"$D/restarts\"\n")

	worker := strings.NewReplacer(
		"/usr/share/udhcpc/default.script", dir+"/default.script",
		"/etc/init.d/dnsmasq", dir+"/dnsmasq",
		"/tmp/", dir+"/tmp/",
	).Replace(easyMeshAgentHandoffWorker(1))
	command := exec.Command("sh", "-c", `PATH="$(cd "$D/bin" && pwd):$PATH"; `+worker)
	command.Env = append(os.Environ(), "D="+dir, "OFFERED="+offered)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("handoff worker failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(dir + easyMeshHandoffReady); err != nil {
		t.Fatalf("the worker did not report the handoff ready: %v", err)
	}
	servers, _ := os.ReadFile(dir + "/servers")
	restarts, _ := os.ReadFile(dir + "/restarts")
	return strings.Join(strings.Fields(string(servers)), " "), strings.Count(string(restarts), "restart")
}

// OpenWrt's udhcpc script drops the DNS servers the Root offers, so a joined
// Agent reached the internet by address but could not look up a name: its cloud
// agent stayed offline and its clock was never set.
func TestAgentHandoffTakesTheRootsDNS(t *testing.T) {
	for _, test := range []struct {
		name, offered, resolvAuto, existing, want string
		restarts                                  int
	}{
		// The first restart is the one that stops the Agent's client DHCP.
		{"offered", "10.10.18.1", "", "", "10.10.18.1", 2},
		{"two offered, one already there", "10.10.18.1 9.9.9.9", "", "9.9.9.9", "9.9.9.9 10.10.18.1", 2},
		{"already configured", "10.10.18.1", "", "10.10.18.1", "10.10.18.1", 1},
		{"none offered falls back to the gateway", "", "", "", "10.10.18.1", 2},
		{"none offered but netifd has one", "", "nameserver 192.168.1.1\n", "", "", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			servers, restarts := runAgentHandoffWorker(t, test.offered, test.resolvAuto, test.existing)
			if servers != test.want || restarts != test.restarts {
				t.Fatalf("servers %q after %d restarts, want %q after %d", servers, restarts, test.want, test.restarts)
			}
		})
	}
}

// The refresh exists because nothing else renews a handed-off Agent's address,
// and it must not reach for the bridge: reloading netifd rebuilds br-lan and
// takes down the Backhaul the exchange travels over.
func TestTheLeaseRefreshRenewsWithoutTouchingTheBridge(t *testing.T) {
	command := easyMeshAgentLeaseRefreshCommand()
	for _, expected := range []string{"udhcpc", "-i " + clientBridgeName, "-q", "-n", "RoobuckAC"} {
		if !strings.Contains(command, expected) {
			t.Fatalf("refresh command is missing %q: %s", expected, command)
		}
	}
	for _, forbidden := range []string{"ubus", "ifup", "ifdown", "wifi", "uci"} {
		if strings.Contains(command, forbidden) {
			t.Fatalf("the refresh performs the disruptive %q: %s", forbidden, command)
		}
	}
}

// Only a handed-off Agent holds an address the Root issued. A Controller issues
// them, and an Agent that has not handed over still owns its own.
func TestOnlyAHandedOffAgentRefreshesItsLease(t *testing.T) {
	if !easyMeshAgentShouldRefreshLease(EasyMeshConfig{Enabled: true, Role: "agent", AgentHandoff: true}) {
		t.Fatal("a handed-off Agent does not refresh the address the Root gave it")
	}
	for _, cfg := range []EasyMeshConfig{
		{Enabled: true, Role: "agent", AgentHandoff: false},
		{Enabled: true, Role: "controller", AgentHandoff: true},
		{Enabled: false, Role: "agent", AgentHandoff: true},
	} {
		if easyMeshAgentShouldRefreshLease(cfg) {
			t.Fatalf("%+v asked the Root to renew an address it does not hold", cfg)
		}
	}
}

// The window an Agent opens for the next chassis must accept the Mesh's own
// answer on its own. Measured on the live Mesh: a chassis paired through such a
// window in 62 seconds, the Mesh engine immediately moved it to the Root — which
// scores a hop closer — and because the topology was only consulted after the
// local station count had risen, the window ran its full five minutes and
// reported that nobody had come, about a chassis that had joined.
func TestADownstreamWindowAcceptsANewDeviceEvenWhenNoStationStays(t *testing.T) {
	baseline := map[string]bool{
		"f2:a8:82:fb:00:a4": true, // the Root
		"de:84:03:11:57:80": true, // this Agent
	}
	joined := map[string]bool{
		"f2:a8:82:fb:00:a4": true,
		"de:84:03:11:57:80": true,
		"f2:a8:82:fb:01:1c": true, // the chassis that just paired
	}

	if easyMeshTopologyHasNewDevice(baseline, baseline) {
		t.Fatal("an unchanged topology was read as a new Agent arriving")
	}
	if !easyMeshTopologyHasNewDevice(joined, baseline) {
		t.Fatal("a chassis that joined was not recognised")
	}
	// A device disappearing is not an arrival.
	shrunk := map[string]bool{"f2:a8:82:fb:00:a4": true}
	if easyMeshTopologyHasNewDevice(shrunk, baseline) {
		t.Fatal("a topology that only lost a device was read as gaining one")
	}
}

// The two signals must be independent: the topology check has to run before, and
// regardless of, the local station count. Nesting it inside the station branch is
// what produced the false negative.
func TestTheTopologyCheckDoesNotDependOnTheStationCount(t *testing.T) {
	source, err := os.ReadFile("easymesh.go")
	if err != nil {
		t.Fatalf("read easymesh.go: %v", err)
	}
	body := string(source)
	start := strings.Index(body, "func maintainDownstreamOnboardingWindow(")
	if start < 0 {
		t.Fatal("maintainDownstreamOnboardingWindow is gone")
	}
	window := body[start:]
	if end := strings.Index(window, "\nfunc "); end > 0 {
		window = window[:end]
	}

	topologyAt := strings.Index(window, "easyMeshTopologyHasNewDevice")
	stationsAt := strings.Index(window, "easyMeshBackhaulBSSStations")
	if topologyAt < 0 || stationsAt < 0 {
		t.Fatalf("the window no longer consults both signals (topology=%d stations=%d)", topologyAt, stationsAt)
	}
	if topologyAt > stationsAt {
		t.Fatal("the topology is consulted after the station count again; a pairing the engine moves away is then missed")
	}
}
