// network.go powers Ark's offline LAN Network Scanner (/network and /api/network/*).
//
// Security design:
//   - All server-side scan endpoints (/api/network/scan, /api/network/scan-stream,
//     /api/network/host, /api/network/portscan-stream) are host-only (s.localOnly)
//     so untrusted LAN guests cannot use the Ark host to port-scan the network.
//   - Only private RFC1918, link-local (169.254.0.0/16), and loopback IPv4 addresses are allowed;
//     public internet IPs are always rejected.
package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type localSubnetInfo struct {
	Interface string `json:"interface"`
	IP        string `json:"ip"`
	CIDR      string `json:"cidr"`
}

type netScanHost struct {
	IP         string   `json:"ip"`
	Hostname   string   `json:"hostname,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	IPv6       string   `json:"ipv6,omitempty"`
	OpenPorts  []int    `json:"open_ports,omitempty"`
	LatencyMS  int64    `json:"latency_ms"`
	ViaARP     bool     `json:"via_arp,omitempty"`
	HasWeb     bool     `json:"has_web,omitempty"`
	HasBonjour bool     `json:"has_bonjour,omitempty"`
	IsGateway  bool     `json:"is_gateway,omitempty"`
	HasUPnP    bool     `json:"has_upnp,omitempty"`
	Pingable   bool     `json:"pingable,omitempty"`
	IsScanner  bool     `json:"is_scanner,omitempty"`
	HasIPv6    bool     `json:"has_ipv6,omitempty"`
	WebURLs    []string `json:"web_urls,omitempty"`
}

var (
	defaultScanPorts = []int{80, 443, 8080, 22, 445, 53, 8443, 3000, 5000, 8000, 8090, 11434}
	webPortSet       = map[int]bool{80: true, 443: true, 3000: true, 5000: true, 8000: true, 8080: true, 8081: true, 8090: true, 8123: true, 8443: true, 9090: true}
)

func isPrivateIPv4(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4.IsPrivate() || v4.IsLoopback() || v4.IsLinkLocalUnicast()
}

func detectLocalIPv4Subnets() []localSubnetInfo {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []localSubnetInfo
	seen := make(map[string]bool)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || !isPrivateIPv4(v4) {
				continue
			}
			ones, bits := ipNet.Mask.Size()
			if bits != 32 {
				continue
			}
			cidrStr := fmt.Sprintf("%d.%d.%d.0/24", v4[0], v4[1], v4[2])
			if ones >= 24 {
				cidrStr = fmt.Sprintf("%s/%d", v4.Mask(ipNet.Mask).String(), ones)
			}
			if seen[cidrStr] {
				continue
			}
			seen[cidrStr] = true
			out = append(out, localSubnetInfo{
				Interface: iface.Name,
				IP:        v4.String(),
				CIDR:      cidrStr,
			})
		}
	}
	return out
}

func localScannerIPSet() map[string]bool {
	set := map[string]bool{"127.0.0.1": true}
	for _, s := range detectLocalIPv4Subnets() {
		set[s.IP] = true
	}
	return set
}

func localScannerHasIPv6() bool {
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() == nil && ipNet.IP.To16() != nil {
				return true
			}
		}
	}
	return false
}

func expandPrivateCIDR(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("subnet CIDR is required (e.g. 192.168.1.0/24)")
	}
	if !strings.Contains(raw, "/") {
		ip := net.ParseIP(raw)
		if ip == nil || !isPrivateIPv4(ip) {
			return nil, fmt.Errorf("only private LAN IPv4 addresses/subnets are allowed")
		}
		v4 := ip.To4()
		raw = fmt.Sprintf("%d.%d.%d.0/24", v4[0], v4[1], v4[2])
	}
	ip, ipNet, err := net.ParseCIDR(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid CIDR %q", raw)
	}
	v4 := ip.To4()
	if v4 == nil || !isPrivateIPv4(v4) {
		return nil, fmt.Errorf("only private LAN IPv4 subnets (10/8, 172.16/12, 192.168/16, 169.254/16, 127/8) are allowed")
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones < 24 {
		return nil, fmt.Errorf("subnet mask must be /24 or smaller (max 256 addresses per scan)")
	}
	base := uint32(ipNet.IP.To4()[0])<<24 | uint32(ipNet.IP.To4()[1])<<16 | uint32(ipNet.IP.To4()[2])<<8 | uint32(ipNet.IP.To4()[3])
	count := uint32(1) << uint32(32-ones)
	if count > 256 {
		count = 256
	}
	ips := make([]string, 0, count)
	for i := uint32(0); i < count; i++ {
		if count > 2 && (i == 0 || i == count-1) {
			continue
		}
		cur := base + i
		candidate := net.IPv4(byte(cur>>24), byte(cur>>16), byte(cur>>8), byte(cur))
		if isPrivateIPv4(candidate) {
			ips = append(ips, candidate.String())
		}
	}
	return ips, nil
}

var (
	arpLineRe       = regexp.MustCompile(`(\d{1,3}(?:\.\d{1,3}){3})\s+\)?(?:at\s+)?([0-9a-fA-F]{2}(?:[:-][0-9a-fA-F]{2}){5})`)
	winRouteGwRe    = regexp.MustCompile(`^\s*0\.0\.0\.0\s+0\.0\.0\.0\s+(\d{1,3}(?:\.\d{1,3}){3})\s+`)
	unixRouteGwRe   = regexp.MustCompile(`default\s+via\s+(\d{1,3}(?:\.\d{1,3}){3})`)
	ipv6NeighLineRe = regexp.MustCompile(`([0-9a-fA-F:]{4,})\s+([0-9a-fA-F]{2}(?:[:-][0-9a-fA-F]{2}){5})`)
)

func readARPTable(ctx context.Context) map[string]string {
	out := make(map[string]string)
	cctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	raw, err := exec.CommandContext(cctx, "arp", "-a").Output()
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		m := arpLineRe.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}
		mac := strings.ToUpper(strings.ReplaceAll(m[2], "-", ":"))
		if mac == "FF:FF:FF:FF:FF:FF" || mac == "00:00:00:00:00:00" {
			continue
		}
		out[m[1]] = mac
	}
	return out
}

// detectDefaultGateways reads the OS routing table to identify the LAN router/gateway IP(s).
func detectDefaultGateways(ctx context.Context) map[string]bool {
	gws := make(map[string]bool)
	cctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	var raw []byte
	var err error
	if runtime.GOOS == "windows" {
		raw, err = exec.CommandContext(cctx, "route", "print", "-4").Output()
	} else {
		raw, err = exec.CommandContext(cctx, "ip", "-4", "route", "show", "default").Output()
	}
	if err != nil {
		return gws
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if m := winRouteGwRe.FindStringSubmatch(line); len(m) == 2 {
			gws[m[1]] = true
		}
		if m := unixRouteGwRe.FindStringSubmatch(line); len(m) == 2 {
			gws[m[1]] = true
		}
	}
	return gws
}

// readIPv6ByMAC returns a map of normalized MAC -> IPv6 address from the OS IPv6 neighbor cache.
func readIPv6ByMAC(ctx context.Context) map[string]string {
	out := make(map[string]string)
	cctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	var raw []byte
	var err error
	if runtime.GOOS == "windows" {
		raw, err = exec.CommandContext(cctx, "netsh", "interface", "ipv6", "show", "neighbors").Output()
	} else {
		raw, err = exec.CommandContext(cctx, "ip", "-6", "neigh", "show").Output()
	}
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		m := ipv6NeighLineRe.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}
		ip6 := net.ParseIP(m[1])
		if ip6 == nil || ip6.To4() != nil || ip6.IsMulticast() {
			continue
		}
		mac := strings.ToUpper(strings.ReplaceAll(m[2], "-", ":"))
		if mac == "FF:FF:FF:FF:FF:FF" || mac == "00:00:00:00:00:00" {
			continue
		}
		if _, exists := out[mac]; !exists {
			out[mac] = ip6.String()
		}
	}
	return out
}

// discoverUPnPHosts sends a single lightweight SSDP M-SEARCH multicast probe and collects responding LAN IPs.
func discoverUPnPHosts(ctx context.Context) map[string]bool {
	found := make(map[string]bool)
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return found
	}
	defer pc.Close()

	dst, err := net.ResolveUDPAddr("udp4", "239.255.255.250:1900")
	if err != nil {
		return found
	}
	probe := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: ssdp:all\r\n\r\n"
	_, _ = pc.WriteTo([]byte(probe), dst)

	deadline := time.Now().Add(450 * time.Millisecond)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = pc.SetReadDeadline(deadline)
	buf := make([]byte, 2048)
	for {
		n, addr, rErr := pc.ReadFrom(buf)
		if rErr != nil || n == 0 {
			break
		}
		if ua, ok := addr.(*net.UDPAddr); ok && ua.IP != nil {
			if v4 := ua.IP.To4(); v4 != nil && isPrivateIPv4(v4) {
				found[v4.String()] = true
			}
		}
	}
	return found
}

// discoverBonjourHosts sends a single mDNS PTR query for _services._dns-sd._udp.local to collect responding IPs.
func discoverBonjourHosts(ctx context.Context) map[string]bool {
	found := make(map[string]bool)
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return found
	}
	defer pc.Close()

	dst, err := net.ResolveUDPAddr("udp4", "224.0.0.251:5353")
	if err != nil {
		return found
	}
	// Minimal DNS query for _services._dns-sd._udp.local PTR (type 12, class IN 1)
	query := []byte{
		0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		9, '_', 's', 'e', 'r', 'v', 'i', 'c', 'e', 's',
		7, '_', 'd', 'n', 's', '-', 's', 'd',
		4, '_', 'u', 'd', 'p',
		5, 'l', 'o', 'c', 'a', 'l', 0,
		0x00, 0x0c, 0x00, 0x01,
	}
	_, _ = pc.WriteTo(query, dst)

	deadline := time.Now().Add(450 * time.Millisecond)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = pc.SetReadDeadline(deadline)
	buf := make([]byte, 2048)
	for {
		n, addr, rErr := pc.ReadFrom(buf)
		if rErr != nil || n == 0 {
			break
		}
		if ua, ok := addr.(*net.UDPAddr); ok && ua.IP != nil {
			if v4 := ua.IP.To4(); v4 != nil && isPrivateIPv4(v4) {
				found[v4.String()] = true
			}
		}
	}
	return found
}

// pingHostOnce performs a single fast OS ICMP echo probe (strictly validated IPv4 only).
func pingHostOnce(ctx context.Context, ip string) (bool, int64) {
	if net.ParseIP(ip).To4() == nil {
		return false, -1
	}
	cctx, cancel := context.WithTimeout(ctx, 260*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(cctx, "ping", "-n", "1", "-w", "180", ip)
	} else {
		cmd = exec.CommandContext(cctx, "ping", "-c", "1", "-W", "1", ip)
	}
	err := cmd.Run()
	if err != nil {
		return false, -1
	}
	return true, time.Since(t0).Milliseconds()
}

func parsePortList(raw string) []int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return append([]int(nil), defaultScanPorts...)
	}
	seen := make(map[int]bool)
	var ports []int
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if a, b, ok := strings.Cut(part, "-"); ok {
			start, e1 := strconv.Atoi(strings.TrimSpace(a))
			end, e2 := strconv.Atoi(strings.TrimSpace(b))
			if e1 != nil || e2 != nil || start < 1 || end > 65535 || start > end {
				continue
			}
			for p := start; p <= end && len(ports) < 128; p++ {
				if !seen[p] {
					seen[p] = true
					ports = append(ports, p)
				}
			}
			continue
		}
		p, err := strconv.Atoi(part)
		if err == nil && p >= 1 && p <= 65535 && !seen[p] && len(ports) < 128 {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	if len(ports) == 0 {
		return append([]int(nil), defaultScanPorts...)
	}
	return ports
}

func lookupHostShort(ctx context.Context, ip string) string {
	rctx, cancel := context.WithTimeout(ctx, 180*time.Millisecond)
	defer cancel()
	names, err := net.DefaultResolver.LookupAddr(rctx, ip)
	if err != nil || len(names) == 0 {
		return ""
	}
	return strings.TrimSuffix(names[0], ".")
}

func probeSingleHost(ctx context.Context, ip string, ports []int, arp map[string]string, ipv6ByMAC map[string]string, gateways, upnp, bonjour, scannerIPs map[string]bool, scannerIPv6 bool) *netScanHost {
	dialer := &net.Dialer{Timeout: 110 * time.Millisecond}
	var openPorts []int
	var webURLs []string
	var bestLat int64 = -1

	// Probe common ports concurrently for this single host so per-host scan takes ~120ms.
	var pmu sync.Mutex
	var pwg sync.WaitGroup
	for _, p := range ports {
		pwg.Add(1)
		go func(port int) {
			defer pwg.Done()
			t0 := time.Now()
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
			if err == nil {
				_ = conn.Close()
				lat := time.Since(t0).Milliseconds()
				pmu.Lock()
				openPorts = append(openPorts, port)
				if bestLat < 0 || lat < bestLat {
					bestLat = lat
				}
				pmu.Unlock()
			}
		}(p)
	}
	var pingOK bool
	var pingLat int64 = -1
	pwg.Add(1)
	go func() {
		defer pwg.Done()
		pingOK, pingLat = pingHostOnce(ctx, ip)
	}()
	pwg.Wait()

	sort.Ints(openPorts)
	for _, p := range openPorts {
		if webPortSet[p] {
			proto := "http"
			if p == 443 || p == 8443 {
				proto = "https"
			}
			webURLs = append(webURLs, fmt.Sprintf("%s://%s:%d", proto, ip, p))
		}
	}

	mac := arp[ip]
	isScanner := scannerIPs[ip]
	isGateway := gateways[ip]
	hasUPnP := upnp[ip]
	hasBonjour := bonjour[ip]

	if !pingOK && len(openPorts) == 0 && mac == "" && !isScanner && !isGateway && !hasUPnP && !hasBonjour {
		return nil
	}

	if bestLat < 0 {
		if pingLat >= 0 {
			bestLat = pingLat
		} else {
			bestLat = 0
		}
	}

	hostname := lookupHostShort(ctx, ip)
	if strings.HasSuffix(strings.ToLower(hostname), ".local") {
		hasBonjour = true
	}

	ip6 := ""
	if mac != "" {
		ip6 = ipv6ByMAC[mac]
	}
	hasIPv6 := ip6 != "" || (isScanner && scannerIPv6)
	if !hasIPv6 && hostname != "" {
		rctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
		if addrs, err := net.DefaultResolver.LookupIP(rctx, "ip6", hostname); err == nil && len(addrs) > 0 {
			ip6 = addrs[0].String()
			hasIPv6 = true
		}
		cancel()
	}

	return &netScanHost{
		IP:         ip,
		Hostname:   hostname,
		MAC:        mac,
		IPv6:       ip6,
		OpenPorts:  openPorts,
		LatencyMS:  bestLat,
		ViaARP:     mac != "" && len(openPorts) == 0 && !pingOK,
		HasWeb:     len(webURLs) > 0,
		HasBonjour: hasBonjour,
		IsGateway:  isGateway,
		HasUPnP:    hasUPnP,
		Pingable:   pingOK,
		IsScanner:  isScanner,
		HasIPv6:    hasIPv6,
		WebURLs:    webURLs,
	}
}

func (s *Server) handleNetworkPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var subnets []localSubnetInfo
	if s.isAdminRequest(r) {
		subnets = detectLocalIPv4Subnets()
	}
	subBytes, _ := json.Marshal(subnets)
	data := PageData{
		Title:             "Network Scanner",
		ActiveNav:         "network",
		StandaloneAllowed: s.isSettingEnabled("allow_standalone_downloads", true),
		LocalSubnetsJSON:  template.JS(subBytes),
	}
	s.render(w, r, "network.html", data)
}

// handleAPINetworkScanStream scans each private LAN host one-by-one and streams SSE progress
// ("scanning", "host", "done") so the UI advances smoothly per host.
func (s *Server) handleAPINetworkScanStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	cidr := strings.TrimSpace(r.URL.Query().Get("cidr"))
	if cidr == "" {
		if subs := detectLocalIPv4Subnets(); len(subs) > 0 {
			cidr = subs[0].CIDR
		} else {
			cidr = "192.168.1.0/24"
		}
	}
	ips, err := expandPrivateCIDR(cidr)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	flusher := initAIChatSSE(w)
	started := time.Now()

	// Gather LAN discovery metadata in parallel before stepping host-by-host.
	var arp map[string]string
	var ipv6ByMAC map[string]string
	var gateways, upnp, bonjour map[string]bool
	var metaWG sync.WaitGroup
	metaWG.Add(5)
	go func() { defer metaWG.Done(); arp = readARPTable(r.Context()) }()
	go func() { defer metaWG.Done(); ipv6ByMAC = readIPv6ByMAC(r.Context()) }()
	go func() { defer metaWG.Done(); gateways = detectDefaultGateways(r.Context()) }()
	go func() { defer metaWG.Done(); upnp = discoverUPnPHosts(r.Context()) }()
	go func() { defer metaWG.Done(); bonjour = discoverBonjourHosts(r.Context()) }()
	metaWG.Wait()

	scannerIPs := localScannerIPSet()
	scannerIPv6 := localScannerHasIPv6()
	total := len(ips)
	foundCount := 0

	for idx, ip := range ips {
		if r.Context().Err() != nil {
			return
		}
		emitSSEEvent(w, flusher, "scanning", map[string]any{
			"ip":    ip,
			"index": idx,
			"total": total,
		})
		host := probeSingleHost(r.Context(), ip, defaultScanPorts, arp, ipv6ByMAC, gateways, upnp, bonjour, scannerIPs, scannerIPv6)
		if host != nil {
			foundCount++
			emitSSEEvent(w, flusher, "host", host)
		}
		emitSSEEvent(w, flusher, "progress", map[string]any{
			"ip":      ip,
			"done":    idx + 1,
			"total":   total,
			"found":   foundCount,
		})
	}

	emitSSEEvent(w, flusher, "done", map[string]any{
		"cidr":        cidr,
		"scanned_ips": total,
		"found":       foundCount,
		"duration_ms": time.Since(started).Milliseconds(),
	})
}

// handleAPINetworkPortScanStream scans a port range [start..end] on a single private LAN IP,
// streaming open ports and progress live over SSE.
func (s *Server) handleAPINetworkPortScanStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	targetIP := strings.TrimSpace(r.URL.Query().Get("ip"))
	ip := net.ParseIP(targetIP)
	if ip == nil || !isPrivateIPv4(ip) {
		writeJSONError(w, http.StatusBadRequest, "only private LAN IPv4 addresses are allowed")
		return
	}
	startPort, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("start")))
	endPort, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("end")))
	if startPort < 1 {
		startPort = 1
	}
	if endPort < startPort || endPort > 65535 {
		endPort = 1024
		if startPort > endPort {
			endPort = startPort
		}
	}

	flusher := initAIChatSSE(w)
	started := time.Now()
	total := endPort - startPort + 1

	const workers = 64
	portCh := make(chan int, 256)
	go func() {
		defer close(portCh)
		for p := startPort; p <= endPort; p++ {
			select {
			case <-r.Context().Done():
				return
			case portCh <- p:
			}
		}
	}()

	var mu sync.Mutex
	scanned := 0
	openCount := 0
	lastEmit := time.Now()
	dialer := &net.Dialer{Timeout: 160 * time.Millisecond}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range portCh {
				if r.Context().Err() != nil {
					return
				}
				t0 := time.Now()
				conn, err := dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(targetIP, strconv.Itoa(p)))
				var open bool
				var lat int64
				var banner string
				if err == nil {
					open = true
					lat = time.Since(t0).Milliseconds()
					// Grab a brief optional banner (e.g. SSH/FTP/SMTP) with a very short read timeout.
					_ = conn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
					br := bufio.NewReader(io.LimitReader(conn, 128))
					if line, _ := br.ReadString('\n'); line != "" {
						banner = strings.TrimSpace(line)
						if len(banner) > 80 {
							banner = banner[:80]
						}
					}
					_ = conn.Close()
				}
				mu.Lock()
				scanned++
				if open {
					openCount++
					emitSSEEvent(w, flusher, "port", map[string]any{
						"port":       p,
						"latency_ms": lat,
						"banner":     banner,
					})
				}
				if scanned == total || time.Since(lastEmit) >= 100*time.Millisecond {
					lastEmit = time.Now()
					emitSSEEvent(w, flusher, "progress", map[string]any{
						"scanned": scanned,
						"total":   total,
						"open":    openCount,
						"current": p,
					})
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	emitSSEEvent(w, flusher, "done", map[string]any{
		"ip":          targetIP,
		"scanned":     scanned,
		"open":        openCount,
		"duration_ms": time.Since(started).Milliseconds(),
	})
}

func (s *Server) handleAPINetworkScan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		CIDR  string `json:"cidr"`
		Ports string `json:"ports"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body)
	if body.CIDR == "" {
		body.CIDR = strings.TrimSpace(r.FormValue("cidr"))
	}
	if body.CIDR == "" {
		if subs := detectLocalIPv4Subnets(); len(subs) > 0 {
			body.CIDR = subs[0].CIDR
		} else {
			body.CIDR = "192.168.1.0/24"
		}
	}
	ips, err := expandPrivateCIDR(body.CIDR)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ports := parsePortList(body.Ports)
	if len(ports) > 16 {
		ports = ports[:16]
	}

	started := time.Now()
	arp := readARPTable(r.Context())
	ipv6ByMAC := readIPv6ByMAC(r.Context())
	gateways := detectDefaultGateways(r.Context())
	upnp := discoverUPnPHosts(r.Context())
	bonjour := discoverBonjourHosts(r.Context())
	scannerIPs := localScannerIPSet()
	scannerIPv6 := localScannerHasIPv6()

	var hosts []netScanHost
	for _, ip := range ips {
		if r.Context().Err() != nil {
			break
		}
		if h := probeSingleHost(r.Context(), ip, ports, arp, ipv6ByMAC, gateways, upnp, bonjour, scannerIPs, scannerIPv6); h != nil {
			hosts = append(hosts, *h)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"cidr":        body.CIDR,
		"scanned_ips": len(ips),
		"ports":       ports,
		"duration_ms": time.Since(started).Milliseconds(),
		"hosts":       hosts,
	})
}

func (s *Server) handleAPINetworkHost(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		IP    string `json:"ip"`
		Ports string `json:"ports"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body)
	targetIP := strings.TrimSpace(body.IP)
	ip := net.ParseIP(targetIP)
	if ip == nil || !isPrivateIPv4(ip) {
		writeJSONError(w, http.StatusBadRequest, "only private LAN IPv4 addresses are allowed")
		return
	}
	ports := parsePortList(body.Ports)

	started := time.Now()
	type portResult struct {
		Port      int   `json:"port"`
		Open      bool  `json:"open"`
		LatencyMS int64 `json:"latency_ms"`
	}

	jobsCh := make(chan int, len(ports))
	for _, p := range ports {
		jobsCh <- p
	}
	close(jobsCh)

	var mu sync.Mutex
	var open []portResult
	dialer := &net.Dialer{Timeout: 200 * time.Millisecond}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobsCh {
				if r.Context().Err() != nil {
					return
				}
				t0 := time.Now()
				conn, err := dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(targetIP, strconv.Itoa(p)))
				if err == nil {
					_ = conn.Close()
					mu.Lock()
					open = append(open, portResult{Port: p, Open: true, LatencyMS: time.Since(t0).Milliseconds()})
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	sort.Slice(open, func(i, j int) bool { return open[i].Port < open[j].Port })
	arp := readARPTable(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"ip":          targetIP,
		"hostname":    lookupHostShort(r.Context(), targetIP),
		"mac":         arp[targetIP],
		"scanned":     len(ports),
		"open_ports":  open,
		"duration_ms": time.Since(started).Milliseconds(),
	})
}
