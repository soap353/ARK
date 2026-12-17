// network.go powers Ark's offline LAN Network Scanner (/network and /api/network/*).
//
// Security design:
//   - Server-side scan endpoints (/api/network/scan, /api/network/host) are host-only (s.localOnly)
//     so untrusted LAN guests cannot use the Ark host to port-scan the network.
//   - Only private RFC1918, link-local (169.254.0.0/16), and loopback IPv4 addresses are allowed;
//     public internet IPs are always rejected.
//   - Host sweeps are capped to 256 IPs and port inspections to 128 ports with tight timeouts.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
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
	IP        string `json:"ip"`
	Hostname  string `json:"hostname,omitempty"`
	MAC       string `json:"mac,omitempty"`
	OpenPorts []int  `json:"open_ports,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
	ViaARP    bool   `json:"via_arp,omitempty"`
}

var defaultScanPorts = []int{80, 443, 22, 8080, 445, 53, 3000, 5000, 8000, 8443, 11434}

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
			// Cap suggested scan subnet to /24 so sweeps stay fast and bounded.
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
			continue // skip network & broadcast address
		}
		cur := base + i
		candidate := net.IPv4(byte(cur>>24), byte(cur>>16), byte(cur>>8), byte(cur))
		if isPrivateIPv4(candidate) {
			ips = append(ips, candidate.String())
		}
	}
	return ips, nil
}

var arpLineRe = regexp.MustCompile(`(\d{1,3}(?:\.\d{1,3}){3})\s+\)?(?:at\s+)?([0-9a-fA-F]{2}(?:[:-][0-9a-fA-F]{2}){5})`)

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
	rctx, cancel := context.WithTimeout(ctx, 220*time.Millisecond)
	defer cancel()
	names, err := net.DefaultResolver.LookupAddr(rctx, ip)
	if err != nil || len(names) == 0 {
		return ""
	}
	return strings.TrimSuffix(names[0], ".")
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
	if body.Ports == "" {
		body.Ports = strings.TrimSpace(r.FormValue("ports"))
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
	arpBefore := readARPTable(r.Context())

	const workers = 48
	jobsCh := make(chan string, len(ips))
	for _, ip := range ips {
		jobsCh <- ip
	}
	close(jobsCh)

	var mu sync.Mutex
	results := make(map[string]*netScanHost)
	dialer := &net.Dialer{Timeout: 180 * time.Millisecond}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobsCh {
				if r.Context().Err() != nil {
					return
				}
				var openPorts []int
				var bestLat int64 = -1
				for _, p := range ports {
					t0 := time.Now()
					conn, derr := dialer.DialContext(r.Context(), "tcp", net.JoinHostPort(ip, strconv.Itoa(p)))
					if derr == nil {
						_ = conn.Close()
						lat := time.Since(t0).Milliseconds()
						if bestLat < 0 || lat < bestLat {
							bestLat = lat
						}
						openPorts = append(openPorts, p)
					}
				}
				mac := arpBefore[ip]
				if len(openPorts) > 0 || mac != "" {
					if bestLat < 0 {
						bestLat = 0
					}
					h := &netScanHost{
						IP:        ip,
						MAC:       mac,
						OpenPorts: openPorts,
						LatencyMS: bestLat,
						ViaARP:    mac != "" && len(openPorts) == 0,
					}
					mu.Lock()
					results[ip] = h
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	// Re-read ARP table after TCP probes (OS populates ARP for responding hosts even when ports are closed).
	arpAfter := readARPTable(r.Context())
	for _, ip := range ips {
		mac := arpAfter[ip]
		if mac == "" {
			continue
		}
		if h, exists := results[ip]; exists {
			if h.MAC == "" {
				h.MAC = mac
			}
		} else {
			results[ip] = &netScanHost{
				IP:     ip,
				MAC:    mac,
				ViaARP: true,
			}
		}
	}

	hosts := make([]netScanHost, 0, len(results))
	var dnsWG sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, h := range results {
		dnsWG.Add(1)
		go func(entry *netScanHost) {
			defer dnsWG.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			entry.Hostname = lookupHostShort(r.Context(), entry.IP)
		}(h)
	}
	dnsWG.Wait()

	for _, h := range results {
		hosts = append(hosts, *h)
	}
	sort.Slice(hosts, func(i, j int) bool {
		a := net.ParseIP(hosts[i].IP).To4()
		b := net.ParseIP(hosts[j].IP).To4()
		for k := 0; k < 4; k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})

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
	dialer := &net.Dialer{Timeout: 260 * time.Millisecond}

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
