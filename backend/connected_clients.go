package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- Constants ----------

const (
	ccMtk24GPath    = "/etc/wireless/mediatek/mt7981.dbdc.b0.dat"
	ccMtk5GPath     = "/etc/wireless/mediatek/mt7981.dbdc.b1.dat"
	ccStaHelperPath = "/usr/bin/mtk_sta_info"

	ccWirelessIF24G = "ra0"
	ccWirelessIF5G  = "rax0"
)

// ---------- Response Types ----------

type ConnectedClient struct {
	Hostname      string `json:"hostname,omitempty"`
	IP            string `json:"ip,omitempty"`
	MAC           string `json:"mac"`
	SSID          string `json:"ssid,omitempty"`
	Band          string `json:"band,omitempty"`
	Interface     string `json:"interface,omitempty"`
	RSSI          int    `json:"rssi,omitempty"`
	Signal        string `json:"signal,omitempty"`
	ConnectedTime string `json:"connected_time,omitempty"`

	// Internal only; not returned to the frontend.
	ConnectedSeconds int `json:"-"`
}

type ConnectedClientModule struct {
	ModuleID string `json:"module_id"`
	Name     string `json:"name"`
	Type     string `json:"type"` // main / ap
	Port     string `json:"port,omitempty"`
	IP       string `json:"ip,omitempty"`
	MAC      string `json:"mac,omitempty"` // Kept for older frontends; equals the br-lan MAC
	BrLanMAC string `json:"br_lan_mac,omitempty"`
	Ra0MAC   string `json:"ra0_mac,omitempty"`
	Rax0MAC  string `json:"rax0_mac,omitempty"`
	// The networks this module actually broadcasts. Both are already read while
	// resolving each station's SSID; keeping them lets a caller describe a module
	// that currently has no clients at all.
	SSID24  string            `json:"ssid_24,omitempty"`
	SSID5   string            `json:"ssid_5,omitempty"`
	Online  bool              `json:"online"`
	Clients []ConnectedClient `json:"clients"`
}

type ConnectedClientsResponse struct {
	Modules              []ConnectedClientModule `json:"modules"`
	CollectionComplete   bool                    `json:"collection_complete"`
	ExpectedAntennaCount int                     `json:"expected_antenna_count"`
	OnlineAntennaCount   int                     `json:"online_antenna_count"`
}

// ---------- Internal Types ----------

type ccDhcpLease struct {
	Hostname string
	IP       string
	MAC      string
}

type ccArpEntry struct {
	IP     string
	MAC    string
	Device string
}

type ccFDBEntry struct {
	MAC  string
	Port string
}

type ccWirelessStation struct {
	MAC              string
	Interface        string
	SSID             string
	Band             string
	RSSI             int
	Signal           string
	ConnectedSeconds int
	ConnectedTime    string
}

type ccMtkStaInfo struct {
	MAC              string `json:"mac"`
	Interface        string `json:"interface"`
	RSSI             int    `json:"rssi"`
	Signal           string `json:"signal"`
	ConnectedSeconds int    `json:"connected_seconds"`
	ConnectedTime    string `json:"connected_time"`

	// The helper may still output these fields; the main backend simply ignores them.
	TXRateRaw string `json:"tx_rate_raw"`
	TXRate    string `json:"tx_rate"`
	RXRateRaw string `json:"rx_rate_raw"`
	RXRate    string `json:"rx_rate"`
}

type ccMtkStaError struct {
	Error string `json:"error"`
}

// ---------- HTTP Handler ----------

func connectedClientsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	if r.Header.Get("Authorization") == "" {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	leases := ccParseLocalDHCPLeases()
	arpByMAC := ccParseLocalARPByMAC()

	// Band/source is decided from each module's own bridge FDB.
	// AC FDB cannot tell whether a client behind an AP is on AP ra0 or rax0,
	// so every AP is queried for its own FDB and station helper output.
	mainModule := ccBuildMainModule(leases, arpByMAC)
	apModules := ccBuildAPModules(leases, arpByMAC)

	linkedPorts := managedAntennaLinkedPortIndexes()
	offline := ccOfflineAntennaModules(linkedPorts, apModules)

	modules := make([]ConnectedClientModule, 0, 1+len(apModules)+len(offline))
	modules = append(modules, mainModule)
	modules = append(modules, apModules...)
	modules = append(modules, offline...)

	expectedAntennaCount := len(linkedPorts)
	if expectedAntennaCount < len(apModules) {
		expectedAntennaCount = len(apModules)
	}

	// A client MAC can briefly appear on more than one AP while roaming or when
	// an AP still has stale station/FDB data. Only keep one confirmed row per MAC
	// in the final online list. The best row is chosen by valid signal first, then
	// stronger RSSI.
	ccDedupeClientsAcrossModules(modules)
	ccDropBackhaulStations(modules, easyMeshLocalBackhaulStationMACs())

	_ = json.NewEncoder(w).Encode(ConnectedClientsResponse{
		Modules:              modules,
		CollectionComplete:   len(apModules) >= expectedAntennaCount,
		ExpectedAntennaCount: expectedAntennaCount,
		OnlineAntennaCount:   len(apModules),
	})
}

// ccDropBackhaulStations removes the Mesh Backhaul stations from the client
// lists.
//
// An Agent reaches its Root by associating to the Root's client-facing BSS with
// an ordinary station, so it lands in the bridge FDB and in the station table
// exactly like a laptop and is collected as a client. It is not one: it is the
// far end of a Mesh hop, and the chassis behind it is already a device in its
// own right. Measured on the Root it showed as a nameless, address-less entry on
// the main module. Nothing associated this way before the Mesh existed, so this
// only appears once a Root has an Agent.
func ccDropBackhaulStations(modules []ConnectedClientModule, backhaulStations map[string]bool) int {
	if len(backhaulStations) == 0 {
		return 0
	}
	dropped := 0
	for i := range modules {
		kept := modules[i].Clients[:0]
		for _, client := range modules[i].Clients {
			if backhaulStations[strings.ToLower(strings.TrimSpace(client.MAC))] {
				dropped++
				continue
			}
			kept = append(kept, client)
		}
		modules[i].Clients = kept
	}
	return dropped
}

// The physical AC LAN links are the expected module count. In this product
// lan1-lan4 are dedicated Antenna uplinks, so a carrier that is up but has no
// successfully queried AP means collection is recovering; it must never be
// reported to the UI as a genuine zero-client result.

// ccOfflineAntennaModules gives a card for each Antenna uplink whose link is up
// but whose Antenna did not answer, so the page shows it as Offline instead of
// leaving it out. An Antenna without power has no link and cannot be told from
// an empty port, so it is not listed.
func ccOfflineAntennaModules(linkedPorts []int, answered []ConnectedClientModule) []ConnectedClientModule {
	present := make(map[string]bool, len(answered))
	for _, mod := range answered {
		present[mod.ModuleID] = true
	}
	var out []ConnectedClientModule
	for _, portIndex := range linkedPorts {
		id := managedAntennaModuleID(portIndex)
		if present[id] {
			continue
		}
		out = append(out, ConnectedClientModule{
			ModuleID: id,
			Name:     apDisplayName("", portIndex),
			Type:     "ap",
			Port:     "lan" + strconv.Itoa(portIndex),
			Online:   false,
			Clients:  []ConnectedClient{},
		})
	}
	return out
}

// ---------- Main Module ----------

func ccBuildMainModule(leases map[string]ccDhcpLease, arpByMAC map[string]ccArpEntry) ConnectedClientModule {
	sid := ccGetLocalSID()

	name := ccLocalHostname(sid)
	if name == "" {
		name = "Main Module"
	}

	ip := ccLocalLanIP(sid)
	if ip == "" {
		ip = ccFallbackLocalLanIP()
	}

	brLanMAC := ccLocalDeviceMAC(sid, "br-lan")
	ra0MAC := ccLocalDeviceMAC(sid, ccWirelessIF24G)
	rax0MAC := ccLocalDeviceMAC(sid, ccWirelessIF5G)
	ssid24 := ccGetLocalSSID24()
	ssid5 := ccGetLocalSSID5()

	stations, err := ccGetLocalWirelessStations(ssid24, ssid5)
	if err != nil {
		log.Printf("connectedClients: local helper failed: %v", err)
	}

	moduleFDB := ccParseBridgeFDB()

	mod := ConnectedClientModule{
		ModuleID: managedMainModuleID,
		Name:     name,
		Type:     "main",
		Port:     "br-lan",
		IP:       ip,
		MAC:      brLanMAC,
		BrLanMAC: brLanMAC,
		Ra0MAC:   ra0MAC,
		Rax0MAC:  rax0MAC,
		SSID24:   ssid24,
		SSID5:    ssid5,
		Online:   true,
		Clients:  nil,
	}

	mod.Clients = ccBuildClientsFromModuleFDBAndStations(&mod, moduleFDB, stations, leases, arpByMAC, ssid24, ssid5)
	return mod
}

// ---------- AP Modules ----------

func ccBuildAPModules(leases map[string]ccDhcpLease, arpByMAC map[string]ccArpEntry) []ConnectedClientModule {
	registry := discoverManagedAPs(true)
	out := make([]ConnectedClientModule, len(registry))
	ready := make([]bool, len(registry))

	var wg sync.WaitGroup
	var mu sync.Mutex

	for index, managed := range registry {
		index := index
		managed := managed

		wg.Add(1)

		go func() {
			defer wg.Done()

			if !ccPingOnce(managed.IP) {
				return
			}

			mod := ccBuildSingleAPModule(managed.IP, leases, arpByMAC)
			mod.ModuleID = managed.ModuleID
			mod.Port = managed.Port
			mod.Name = apDisplayName(mod.Name, managed.PortIndex)

			mu.Lock()
			out[index] = mod
			ready[index] = true
			mu.Unlock()
		}()
	}

	wg.Wait()

	ordered := make([]ConnectedClientModule, 0, len(out))
	for index, module := range out {
		if ready[index] {
			ordered = append(ordered, module)
		}
	}
	return ordered
}

func ccBuildSingleAPModule(ip string, leases map[string]ccDhcpLease, arpByMAC map[string]ccArpEntry) ConnectedClientModule {
	name := ccRemoteHostname(ip)
	if name == "" {
		name = "RoobuckAP"
	}

	brLanMAC := ccRemoteDeviceMAC(ip, "br-lan")
	ra0MAC := ccRemoteDeviceMAC(ip, ccWirelessIF24G)
	rax0MAC := ccRemoteDeviceMAC(ip, ccWirelessIF5G)
	ssid24 := ccGetRemoteSSID24(ip)
	ssid5 := ccGetRemoteSSID5(ip)

	stations, err := ccGetRemoteWirelessStations(ip, ssid24, ssid5)
	if err != nil {
		log.Printf("connectedClients: remote helper failed ip=%s err=%v", ip, err)
	}

	moduleFDB := ccGetRemoteBridgeFDB(ip)

	mod := ConnectedClientModule{
		Name:     name,
		Type:     "ap",
		IP:       ip,
		MAC:      brLanMAC,
		BrLanMAC: brLanMAC,
		Ra0MAC:   ra0MAC,
		Rax0MAC:  rax0MAC,
		SSID24:   ssid24,
		SSID5:    ssid5,
		Online:   true,
		Clients:  nil,
	}

	mod.Clients = ccBuildClientsFromModuleFDBAndStations(&mod, moduleFDB, stations, leases, arpByMAC, ssid24, ssid5)
	return mod
}

// ---------- Station Helper ----------

func ccGetLocalWirelessStations(ssid24 string, ssid5 string) ([]ccWirelessStation, error) {
	stations := make([]ccWirelessStation, 0)

	raw24, err24 := ccRunLocalStaHelper(ccWirelessIF24G)
	if err24 == nil {
		stations = append(stations, ccParseStaHelperJSON(raw24, ssid24, ccWirelessIF24G, "2.4G")...)
	} else {
		log.Printf("connectedClients: local 2.4G helper failed: %v", err24)
	}

	raw5, err5 := ccRunLocalStaHelper(ccWirelessIF5G)
	if err5 == nil {
		stations = append(stations, ccParseStaHelperJSON(raw5, ssid5, ccWirelessIF5G, "5G")...)
	} else {
		log.Printf("connectedClients: local 5G helper failed: %v", err5)
	}

	if err24 != nil && err5 != nil {
		return nil, fmt.Errorf("both local station helpers failed: 2g=%v 5g=%v", err24, err5)
	}

	return stations, nil
}

func ccGetRemoteWirelessStations(ip string, ssid24 string, ssid5 string) ([]ccWirelessStation, error) {
	stations := make([]ccWirelessStation, 0)

	raw24, err24 := ccRunRemoteStaHelper(ip, ccWirelessIF24G)
	if err24 == nil {
		stations = append(stations, ccParseStaHelperJSON(raw24, ssid24, ccWirelessIF24G, "2.4G")...)
	} else {
		log.Printf("connectedClients: remote 2.4G helper failed ip=%s err=%v", ip, err24)
	}

	raw5, err5 := ccRunRemoteStaHelper(ip, ccWirelessIF5G)
	if err5 == nil {
		stations = append(stations, ccParseStaHelperJSON(raw5, ssid5, ccWirelessIF5G, "5G")...)
	} else {
		log.Printf("connectedClients: remote 5G helper failed ip=%s err=%v", ip, err5)
	}

	if err24 != nil && err5 != nil {
		return nil, fmt.Errorf("both remote station helpers failed for %s: 2g=%v 5g=%v", ip, err24, err5)
	}

	return stations, nil
}

func ccRunLocalStaHelper(iface string) (string, error) {
	cmd := exec.Command(ccStaHelperPath, iface)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("exec %s %s failed: %v output=%s", ccStaHelperPath, iface, err, string(out))
	}

	return string(out), nil
}

func ccRunRemoteStaHelper(ip string, iface string) (string, error) {

	res, err := ubusCallJSONAt(ip, AnonSID, "file", "exec", map[string]any{
		"command": ccStaHelperPath,
		"params":  []string{iface},
	})
	if err != nil {
		return "", err
	}

	if stdout, ok := res["stdout"].(string); ok {
		return stdout, nil
	}

	if data, ok := res["data"].(string); ok {
		return data, nil
	}

	return "", fmt.Errorf("remote helper returned no stdout")
}

func ccParseStaHelperJSON(raw string, ssid string, iface string, band string) []ccWirelessStation {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	var errPayload ccMtkStaError
	if err := json.Unmarshal([]byte(raw), &errPayload); err == nil && errPayload.Error != "" {
		log.Printf("connectedClients: helper json error iface=%s band=%s: %s", iface, band, errPayload.Error)
		return nil
	}

	var arr []ccMtkStaInfo
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		log.Printf("connectedClients: parse helper json failed iface=%s band=%s: %v raw=%s", iface, band, err, raw)
		return nil
	}

	out := make([]ccWirelessStation, 0, len(arr))

	for _, item := range arr {
		mac := strings.ToUpper(strings.TrimSpace(item.MAC))
		if mac == "" {
			continue
		}

		actualIface := strings.TrimSpace(item.Interface)
		if actualIface == "" {
			actualIface = iface
		}

		signal := item.Signal
		if signal == "" {
			signal = ccSignalText(item.RSSI)
		}

		connectedTime := item.ConnectedTime
		if connectedTime == "" && item.ConnectedSeconds > 0 {
			connectedTime = ccFormatDuration(item.ConnectedSeconds)
		}

		out = append(out, ccWirelessStation{
			MAC:              mac,
			Interface:        actualIface,
			SSID:             ssid,
			Band:             band,
			RSSI:             item.RSSI,
			Signal:           signal,
			ConnectedSeconds: item.ConnectedSeconds,
			ConnectedTime:    connectedTime,
		})
	}

	return out
}

// ---------- Module-local FDB + station merge ----------
//
// Important: On this MTK firmware, the helper output can sometimes contain the
// same MAC when called on both ra0 and rax0. Therefore the source of truth for
// band/interface is the module's own bridge FDB port:
//   ra0  -> 2.4G
//   rax0 -> 5G
// The helper only supplies RSSI and connected time. DHCP/ARP only supplies name/IP.

func ccBuildClientsFromModuleFDBAndStations(
	mod *ConnectedClientModule,
	moduleFDB []ccFDBEntry,
	stations []ccWirelessStation,
	leases map[string]ccDhcpLease,
	arpByMAC map[string]ccArpEntry,
	ssid24 string,
	ssid5 string,
) []ConnectedClient {
	if mod == nil {
		return nil
	}

	wirelessPortByMAC := ccWirelessFDBPortByMAC(moduleFDB)
	stationCandidates := ccStationCandidatesByMAC(stations)
	excludedMACs := ccModuleOwnMACSet(mod)

	macSet := make(map[string]bool)
	for mac := range wirelessPortByMAC {
		macSet[mac] = true
	}
	for mac := range stationCandidates {
		macSet[mac] = true
	}

	clients := make([]ConnectedClient, 0, len(macSet))

	for mac := range macSet {
		mac = strings.ToUpper(strings.TrimSpace(mac))
		if !ccIsUnicastMAC(mac) {
			continue
		}
		if excludedMACs[mac] {
			continue
		}

		port := wirelessPortByMAC[mac]
		candidates := stationCandidates[mac]
		station, hasStation := ccPickStationCandidate(candidates, port)

		// Only the module-local wireless FDB proves the client is currently attached
		// to this module. Helper-only station entries can be stale after roaming, so
		// do not show them as confirmed online clients.
		if port == "" {
			continue
		}

		client := ConnectedClient{
			MAC:      mac,
			Hostname: "(unknown)",
			Signal:   "Unknown",
		}

		if hasStation {
			client.SSID = station.SSID
			client.Band = station.Band
			client.RSSI = station.RSSI
			client.Signal = station.Signal
			client.ConnectedTime = station.ConnectedTime
			client.ConnectedSeconds = station.ConnectedSeconds
			client.Interface = station.Interface
		}

		// Override band/SSID with the module-local bridge FDB port when available.
		// This fixes false 5G display when mtk_sta_info returns the same MAC from rax0.
		switch port {
		case ccWirelessIF24G:
			client.Band = "2.4G"
			client.SSID = ssid24
			client.Interface = ccWirelessIF24G
		case ccWirelessIF5G:
			client.Band = "5G"
			client.SSID = ssid5
			client.Interface = ccWirelessIF5G
		}

		if lease, ok := leases[mac]; ok {
			if strings.TrimSpace(lease.Hostname) != "" {
				client.Hostname = lease.Hostname
			}
			if strings.TrimSpace(lease.IP) != "" {
				client.IP = lease.IP
			}
		}

		if arp, ok := arpByMAC[mac]; ok && strings.TrimSpace(arp.IP) != "" {
			client.IP = arp.IP
		}

		if client.Band == "" {
			client.Band = "Unknown"
		}
		if client.SSID == "" {
			client.SSID = ""
		}
		if client.Signal == "" {
			client.Signal = ccSignalText(client.RSSI)
		}

		// Only show confirmed online wireless clients. Rows with Unknown signal are
		// usually stale FDB/DHCP leftovers or helper misses, so do not include them
		// in the confirmed connected-client list.
		if !ccClientHasKnownSignal(client) {
			continue
		}

		clients = append(clients, client)
	}

	ccSortClients(clients)
	return clients
}

func ccWirelessFDBPortByMAC(entries []ccFDBEntry) map[string]string {
	out := make(map[string]string)

	for _, entry := range entries {
		mac := strings.ToUpper(strings.TrimSpace(entry.MAC))
		port := strings.TrimSpace(entry.Port)

		if mac == "" || port == "" {
			continue
		}

		if port != ccWirelessIF24G && port != ccWirelessIF5G {
			continue
		}

		if !ccIsUnicastMAC(mac) {
			continue
		}

		// Prefer an existing wireless port if present; usually there is only one.
		if _, exists := out[mac]; !exists {
			out[mac] = port
		}
	}

	return out
}

func ccStationCandidatesByMAC(stations []ccWirelessStation) map[string][]ccWirelessStation {
	out := make(map[string][]ccWirelessStation)

	for _, station := range stations {
		mac := strings.ToUpper(strings.TrimSpace(station.MAC))
		if mac == "" || !ccIsUnicastMAC(mac) {
			continue
		}

		out[mac] = append(out[mac], station)
	}

	return out
}

func ccClientHasKnownSignal(client ConnectedClient) bool {
	signal := strings.ToLower(strings.TrimSpace(client.Signal))

	if signal == "" || signal == "unknown" {
		return false
	}

	// RSSI=0 is what the helper uses when it did not return a real station RSSI.
	if client.RSSI == 0 {
		return false
	}

	return true
}

func ccDedupeClientsAcrossModules(modules []ConnectedClientModule) {
	type bestClientLocation struct {
		ModuleIndex int
		Client      ConnectedClient
	}

	bestByMAC := make(map[string]bestClientLocation)

	for moduleIndex := range modules {
		for _, client := range modules[moduleIndex].Clients {
			mac := strings.ToUpper(strings.TrimSpace(client.MAC))
			if mac == "" || !ccIsUnicastMAC(mac) {
				continue
			}

			current := bestClientLocation{
				ModuleIndex: moduleIndex,
				Client:      client,
			}

			previous, exists := bestByMAC[mac]
			if !exists || ccClientIsBetter(current.Client, previous.Client) {
				bestByMAC[mac] = current
			}
		}
	}

	grouped := make([][]ConnectedClient, len(modules))
	for _, best := range bestByMAC {
		grouped[best.ModuleIndex] = append(grouped[best.ModuleIndex], best.Client)
	}

	for moduleIndex := range modules {
		modules[moduleIndex].Clients = grouped[moduleIndex]
		ccSortModuleClients(&modules[moduleIndex])
	}
}

func ccClientIsBetter(a ConnectedClient, b ConnectedClient) bool {
	aKnown := ccClientHasKnownSignal(a)
	bKnown := ccClientHasKnownSignal(b)

	if aKnown != bKnown {
		return aKnown
	}

	// RSSI values are negative; a larger number is stronger, e.g. -39 is better than -72.
	if a.RSSI != b.RSSI {
		return a.RSSI > b.RSSI
	}

	// Prefer a row with station time, then richer DHCP/ARP metadata.
	if (a.ConnectedSeconds > 0) != (b.ConnectedSeconds > 0) {
		return a.ConnectedSeconds > 0
	}
	if (strings.TrimSpace(a.IP) != "") != (strings.TrimSpace(b.IP) != "") {
		return strings.TrimSpace(a.IP) != ""
	}
	if ccHostnameKnown(a.Hostname) != ccHostnameKnown(b.Hostname) {
		return ccHostnameKnown(a.Hostname)
	}

	return false
}

func ccHostnameKnown(hostname string) bool {
	hostname = strings.TrimSpace(hostname)
	return hostname != "" && hostname != "(unknown)" && hostname != "*" && hostname != "?"
}

func ccPickStationCandidate(candidates []ccWirelessStation, desiredPort string) (ccWirelessStation, bool) {
	if len(candidates) == 0 {
		return ccWirelessStation{}, false
	}

	desiredPort = strings.TrimSpace(desiredPort)
	if desiredPort != "" {
		for _, candidate := range candidates {
			if strings.EqualFold(candidate.Interface, desiredPort) {
				return candidate, true
			}
		}
	}

	// Prefer a candidate with actual RSSI/time over an empty one.
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if best.RSSI == 0 && candidate.RSSI != 0 {
			best = candidate
			continue
		}
		if best.ConnectedSeconds == 0 && candidate.ConnectedSeconds > 0 {
			best = candidate
		}
	}

	return best, true
}

func ccModuleOwnMACSet(mod *ConnectedClientModule) map[string]bool {
	out := make(map[string]bool)
	if mod == nil {
		return out
	}

	for _, mac := range []string{mod.MAC, mod.BrLanMAC, mod.Ra0MAC, mod.Rax0MAC} {
		mac = strings.ToUpper(strings.TrimSpace(mac))
		if mac != "" {
			out[mac] = true
		}
	}

	return out
}

func ccGetRemoteBridgeFDB(ip string) []ccFDBEntry {

	// Do not call "bridge" directly here. On many OpenWrt images ubus file.exec
	// does not get the same PATH as an interactive shell, so "bridge" can be
	// missing even though /usr/sbin/bridge exists. If this fails, the UI falls
	// back to helper data and duplicate MACs can be shown on the wrong band.
	cmd := `
PATH=/usr/sbin:/usr/bin:/sbin:/bin
if command -v bridge >/dev/null 2>&1; then
	bridge fdb show br br-lan
elif [ -x /usr/sbin/bridge ]; then
	/usr/sbin/bridge fdb show br br-lan
elif [ -x /sbin/bridge ]; then
	/sbin/bridge fdb show br br-lan
else
	exit 127
fi
`

	res, err := ubusCallJSONAt(ip, AnonSID, "file", "exec", map[string]any{
		"command": "sh",
		"params":  []string{"-c", cmd},
	})
	if err != nil {
		log.Printf("connectedClients: remote bridge fdb failed ip=%s err=%v", ip, err)
		return nil
	}

	out := ""
	if stdout, ok := res["stdout"].(string); ok {
		out = stdout
	} else if data, ok := res["data"].(string); ok {
		out = data
	}

	entries := ccParseBridgeFDBText(out)
	if len(entries) == 0 {
		log.Printf("connectedClients: remote bridge fdb empty ip=%s raw=%q", ip, strings.TrimSpace(out))
	}

	return entries
}

func ccParseBridgeFDBText(raw string) []ccFDBEntry {
	lines := strings.Split(string(raw), "\n")
	reLine := regexp.MustCompile(`(?i)^([0-9a-f:]{17})\s+dev\s+([^\s]+)\b`)

	out := make([]ccFDBEntry, 0)
	seen := make(map[string]bool)

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		lower := strings.ToLower(line)

		if strings.Contains(lower, " self ") ||
			strings.Contains(lower, " permanent") ||
			strings.Contains(lower, " vlan ") {
			continue
		}

		m := reLine.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}

		mac := strings.ToUpper(m[1])
		port := m[2]

		if port == "br-lan" {
			continue
		}

		key := mac + "|" + port
		if seen[key] {
			continue
		}

		seen[key] = true
		out = append(out, ccFDBEntry{MAC: mac, Port: port})
	}

	return out
}

func ccIsUnicastMAC(mac string) bool {
	mac = strings.ToUpper(strings.TrimSpace(mac))

	if mac == "" || mac == "00:00:00:00:00:00" || mac == "FF:FF:FF:FF:FF:FF" {
		return false
	}

	parts := strings.Split(mac, ":")
	if len(parts) != 6 {
		return false
	}

	first, err := strconv.ParseUint(parts[0], 16, 8)
	if err != nil {
		return false
	}

	if first&1 == 1 {
		return false
	}

	return true
}

// ---------- Sort ----------

func ccSortModuleClients(mod *ConnectedClientModule) {
	ccSortClients(mod.Clients)
}

func ccSortClients(clients []ConnectedClient) {
	sort.Slice(clients, func(i, j int) bool {
		if clients[i].Hostname == clients[j].Hostname {
			return clients[i].MAC < clients[j].MAC
		}

		return clients[i].Hostname < clients[j].Hostname
	})
}

// ---------- DHCP / ARP / FDB ----------

func ccParseLocalDHCPLeases() map[string]ccDhcpLease {
	f, err := os.Open("/tmp/dhcp.leases")
	if err != nil {
		return map[string]ccDhcpLease{}
	}
	defer f.Close()

	out := make(map[string]ccDhcpLease)

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}

		mac := strings.ToUpper(fields[1])
		ip := fields[2]
		hostname := fields[3]

		if hostname == "" || hostname == "*" || hostname == "?" {
			hostname = "(unknown)"
		}

		out[mac] = ccDhcpLease{
			Hostname: hostname,
			IP:       ip,
			MAC:      mac,
		}
	}

	return out
}

func ccParseLocalARPByMAC() map[string]ccArpEntry {
	f, err := os.Open("/proc/net/arp")
	if err != nil {
		return map[string]ccArpEntry{}
	}
	defer f.Close()

	out := make(map[string]ccArpEntry)

	sc := bufio.NewScanner(f)
	first := true

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}

		if first {
			first = false
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}

		ip := fields[0]
		flags := strings.ToLower(fields[2])
		mac := strings.ToUpper(fields[3])
		dev := fields[5]

		if flags != "0x2" {
			continue
		}

		if mac == "" || mac == "00:00:00:00:00:00" {
			continue
		}

		out[mac] = ccArpEntry{
			IP:     ip,
			MAC:    mac,
			Device: dev,
		}
	}

	return out
}

func ccParseBridgeFDB() []ccFDBEntry {
	cmd := `
PATH=/usr/sbin:/usr/bin:/sbin:/bin
if command -v bridge >/dev/null 2>&1; then
	bridge fdb show br br-lan
elif [ -x /usr/sbin/bridge ]; then
	/usr/sbin/bridge fdb show br br-lan
elif [ -x /sbin/bridge ]; then
	/sbin/bridge fdb show br br-lan
else
	exit 127
fi
`

	raw, err := exec.Command("sh", "-c", cmd).Output()
	if err != nil {
		log.Printf("connectedClients: bridge fdb error: %v", err)
		return nil
	}

	entries := ccParseBridgeFDBText(string(raw))
	if len(entries) == 0 {
		log.Printf("connectedClients: local bridge fdb empty raw=%q", strings.TrimSpace(string(raw)))
	}

	return entries
}

// ---------- SSID ----------

func ccGetLocalSSID24() string {
	return ccGetLocalSSIDFromPath(ccMtk24GPath)
}

func ccGetLocalSSID5() string {
	return ccGetLocalSSIDFromPath(ccMtk5GPath)
}

func ccGetLocalSSIDFromPath(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return ccParseSSIDFromDat(string(b))
}

func ccGetRemoteSSID24(ip string) string {
	return ccGetRemoteSSIDFromPath(ip, ccMtk24GPath, ccGetLocalSSID24())
}

func ccGetRemoteSSID5(ip string) string {
	return ccGetRemoteSSIDFromPath(ip, ccMtk5GPath, ccGetLocalSSID5())
}

func ccGetRemoteSSIDFromPath(ip string, path string, fallback string) string {

	res, err := ubusCallJSONAt(ip, AnonSID, "file", "read", map[string]any{
		"path": path,
	})
	if err != nil {
		return fallback
	}

	if data, ok := res["data"].(string); ok {
		ssid := ccParseSSIDFromDat(data)
		if ssid != "" {
			return ssid
		}
	}

	return fallback
}

func ccParseSSIDFromDat(content string) string {
	lines := strings.Split(content, "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)

		if strings.HasPrefix(line, "SSID1=") {
			return strings.TrimPrefix(line, "SSID1=")
		}
	}

	return ""
}

// ---------- Module Info Helpers ----------

func ccGetLocalSID() string {
	// Items the AC can read anonymously (system board, the dhcp.leases file, ...) use AnonSID; uci reads that need
	// authentication fail anonymously and the caller falls back. The old root login with an empty password never worked anyway.
	return AnonSID
}

func ccLocalHostname(sid string) string {
	if sid == "" {
		return ""
	}

	params := map[string]any{
		"config":  "system",
		"section": "@system[0]",
	}

	res, err := ubusCallJSONLocal(sid, "uci", "get", params)
	if err == nil {
		if values, ok := res["values"].(map[string]any); ok {
			if hostname, ok2 := values["hostname"].(string); ok2 && hostname != "" {
				return hostname
			}
		}
	}

	board, err := ubusCallJSONLocal(sid, "system", "board", nil)
	if err == nil {
		if hostname, ok := board["hostname"].(string); ok && hostname != "" {
			return hostname
		}
	}

	return ""
}

func ccLocalLanIP(sid string) string {
	if sid == "" {
		return ""
	}

	st, err := ubusCallJSONLocal(sid, "network.interface.lan", "status", nil)
	if err != nil {
		return ""
	}

	if arr, ok := st["ipv4-address"].([]any); ok && len(arr) > 0 {
		if m, ok2 := arr[0].(map[string]any); ok2 {
			if addr, ok3 := m["address"].(string); ok3 {
				return addr
			}
		}
	}

	return ""
}

func ccFallbackLocalLanIP() string {
	out, err := exec.Command(
		"sh",
		"-c",
		"ip -4 addr show br-lan 2>/dev/null | awk '/inet /{print $2}' | cut -d/ -f1 | head -n1",
	).Output()

	if err == nil {
		ip := strings.TrimSpace(string(out))
		if ip != "" {
			return ip
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	for _, iface := range ifaces {
		if iface.Name != "br-lan" {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			return ""
		}

		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}

			ip4 := ipnet.IP.To4()
			if ip4 != nil {
				return ip4.String()
			}
		}
	}

	return ""
}

func ccLocalDeviceMAC(sid string, dev string) string {
	if dev == "" {
		return ""
	}

	// 1. Prefer ubus
	if sid != "" {
		st, err := ubusCallJSONLocal(sid, "network.device", "status", map[string]any{
			"name": dev,
		})
		if err == nil {
			if mac, ok := st["macaddr"].(string); ok && ccValidMAC(mac) {
				return strings.ToUpper(mac)
			}
		}
	}

	// 2. Local fallback: read the Linux netdev address directly
	return ccReadSysfsMAC(dev)
}

func ccReadSysfsMAC(dev string) string {
	if dev == "" {
		return ""
	}

	b, err := os.ReadFile("/sys/class/net/" + dev + "/address")
	if err != nil {
		return ""
	}

	mac := strings.TrimSpace(string(b))
	if !ccValidMAC(mac) {
		return ""
	}

	return strings.ToUpper(mac)
}

func ccRemoteDeviceMAC(ip string, dev string) string {

	if ip == "" || dev == "" {
		return ""
	}

	// 1. Prefer ubus network.device status
	st, err := ubusCallJSONAt(ip, AnonSID, "network.device", "status", map[string]any{
		"name": dev,
	})
	if err == nil {
		if mac, ok := st["macaddr"].(string); ok && ccValidMAC(mac) {
			return strings.ToUpper(mac)
		}
	}

	// 2. Fallback: read /sys/class/net/<dev>/address remotely
	if mac := ccRemoteReadSysfsMAC(ip, dev); mac != "" {
		return mac
	}

	// 3. Fallback: run ifconfig <dev> remotely and parse HWaddr
	if mac := ccRemoteReadIfconfigMAC(ip, dev); mac != "" {
		return mac
	}

	return ""
}

func ccRemoteReadSysfsMAC(ip string, dev string) string {

	if ip == "" || dev == "" {
		return ""
	}

	res, err := ubusCallJSONAt(ip, AnonSID, "file", "read", map[string]any{
		"path": "/sys/class/net/" + dev + "/address",
	})
	if err != nil {
		return ""
	}

	if data, ok := res["data"].(string); ok {
		mac := strings.TrimSpace(data)
		if ccValidMAC(mac) {
			return strings.ToUpper(mac)
		}
	}

	return ""
}

func ccRemoteReadIfconfigMAC(ip string, dev string) string {

	if ip == "" || dev == "" {
		return ""
	}

	res, err := ubusCallJSONAt(ip, AnonSID, "file", "exec", map[string]any{
		"command": "ifconfig",
		"params":  []string{dev},
	})
	if err != nil {
		return ""
	}

	out := ""

	if stdout, ok := res["stdout"].(string); ok {
		out = stdout
	} else if data, ok := res["data"].(string); ok {
		out = data
	}

	if out == "" {
		return ""
	}

	re := regexp.MustCompile(`(?i)(?:HWaddr|ether)\s+([0-9a-f:]{17})`)
	m := re.FindStringSubmatch(out)

	if len(m) >= 2 && ccValidMAC(m[1]) {
		return strings.ToUpper(m[1])
	}

	return ""
}

func ccValidMAC(mac string) bool {
	mac = strings.ToUpper(strings.TrimSpace(mac))

	if mac == "" ||
		mac == "00:00:00:00:00:00" ||
		mac == "FF:FF:FF:FF:FF:FF" {
		return false
	}

	parts := strings.Split(mac, ":")
	if len(parts) != 6 {
		return false
	}

	for _, p := range parts {
		if len(p) != 2 {
			return false
		}

		if _, err := strconv.ParseUint(p, 16, 8); err != nil {
			return false
		}
	}

	return true
}

func ccRemoteHostname(ip string) string {

	params := map[string]any{
		"config":  "system",
		"section": "@system[0]",
	}

	res, err := ubusCallJSONAt(ip, AnonSID, "uci", "get", params)
	if err == nil {
		if values, ok := res["values"].(map[string]any); ok {
			if hostname, ok2 := values["hostname"].(string); ok2 && hostname != "" {
				return hostname
			}
		}
	}

	board, err := ubusCallJSONAt(ip, AnonSID, "system", "board", nil)
	if err == nil {
		if hostname, ok := board["hostname"].(string); ok && hostname != "" {
			return hostname
		}
	}

	return ""
}

// ---------- Small Helpers ----------

func ccPingOnce(ip string) bool {
	cmd := exec.Command("ping", "-c", "1", "-W", "1", ip)
	return cmd.Run() == nil
}

func ccSignalText(rssi int) string {
	if rssi == 0 {
		return "Unknown"
	}
	if rssi >= -55 {
		return "Excellent"
	}
	if rssi >= -67 {
		return "Good"
	}
	if rssi >= -75 {
		return "Fair"
	}
	return "Weak"
}

func ccFormatDuration(seconds int) string {
	if seconds <= 0 {
		return ""
	}

	d := time.Duration(seconds) * time.Second

	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60

	if h > 0 {
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	}

	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}

	return fmt.Sprintf("%ds", s)
}

func ccIPSortKey(ip string) int {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return 0
	}

	last, err := strconv.Atoi(parts[3])
	if err != nil {
		return 0
	}

	return last
}
