// peers.go lets multiple Ark devices on the same local network discover each other
// automatically — zero configuration required.
//
// Every 5 seconds each Ark broadcasts a tiny JSON UDP beacon on port 41234. When another
// Ark hears it, it lists that peer's shared Library items and proxies read-only paths
// (/read/zim/, /media/, /api/zim/) through /peer/<id>/... with strict SSRF allowlisting.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ark/internal/jobs"
)

const (
	peerDiscoveryPort  = 41234
	peerBeaconMagic    = "ark-peer-v1"
	peerBeaconInterval = 5 * time.Second
	peerStaleTTL       = 20 * time.Second
)

type peerBeacon struct {
	Magic          string `json:"magic"`
	InstanceID     string `json:"id"`
	Name           string `json:"name"`
	Port           string `json:"port"`
	AllowDownloads bool   `json:"allow_downloads"`
}

var (
	sharedLANPeerTransport = http.DefaultTransport.(*http.Transport).Clone()
	sharedLANPeerClient    = &http.Client{
		Timeout:   5 * time.Second,
		Transport: sharedLANPeerTransport,
	}
)

type discoveredPeerRecord struct {
	InstanceID     string
	Name           string
	PeerType       string // "ark", "nomad", "kiwix", "opds"
	BaseURL        string
	AllowDownloads bool
	LastSeen       time.Time
}

// PeerCatalogItem is an item exposed by another Ark instance over LAN.
type PeerCatalogItem struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category"`
	Size        string `json:"size"`
	SizeBytes   int64  `json:"size_bytes"`
	Date        string `json:"date"`
	RelPath     string `json:"rel_path"`
	FileName    string `json:"file_name"`
	OpenURL     string `json:"open_url"`
	IconURL     string `json:"icon_url"`
	Stem        string `json:"stem,omitempty"`
}

// PeerCatalogResponse is returned by GET /api/peers/catalog.
type PeerCatalogResponse struct {
	OK             bool              `json:"ok"`
	Discoverable   bool              `json:"discoverable"`
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	AllowDownloads bool              `json:"allow_downloads"`
	Items          []PeerCatalogItem `json:"items"`
}

// PeerLibraryView is returned to the Library UI for each reachable peer with content.
type PeerLibraryView struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	PeerType       string            `json:"peer_type,omitempty"`
	BaseURL        string            `json:"base_url"`
	AllowDownloads bool              `json:"allow_downloads"`
	Items          []PeerCatalogItem `json:"items"`
}

func (s *Server) isPeerDiscoverable() bool {
	return s.isSettingEnabled("peer_discoverable", true)
}

func (s *Server) isPeerDownloadsAllowed() bool {
	return s.isSettingEnabled("peer_allow_downloads", true)
}

func (s *Server) peerDisplayName() string {
	cfg := s.fetchSettings()
	name := strings.TrimSpace(cfg["device_name"])
	if name != "" && !strings.EqualFold(name, "ark") {
		return name
	}
	if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" {
		return strings.TrimSpace(hn)
	}
	if name != "" {
		return name
	}
	return "Ark"
}

func (s *Server) listenPort() string {
	cfg := s.fetchSettings()
	if p := strings.TrimSpace(cfg["port"]); p != "" {
		return p
	}
	return "8080"
}

func (s *Server) parseManualPeerHosts() []string {
	raw := strings.TrimSpace(s.fetchSettings()["peer_manual_hosts"])
	if raw == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	var out []string
	seen := make(map[string]bool)
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !strings.HasPrefix(f, "http://") && !strings.HasPrefix(f, "https://") {
			f = "http://" + f
		}
		f = strings.TrimRight(f, "/")
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// StartPeerDiscovery starts zero-dependency UDP LAN beacon broadcast/listening
// plus periodic private-LAN discovery of NOMAD, Kiwix-Serve, and OPDS hubs.
// shortcut: UDP broadcast is subnet-local (won't cross L3 routers); manual peer_manual_hosts in Settings covers routed/isolated subnets.
func (s *Server) StartPeerDiscovery(ctx context.Context) {
	go s.runPeerListener(ctx)
	go s.runPeerBroadcaster(ctx)
	go s.runExternalHubScanner(ctx)
}

func stablePeerID(prefix, baseURL string) string {
	sum := sha256.Sum256([]byte(prefix + "|" + strings.TrimRight(baseURL, "/")))
	return prefix + "-" + hex.EncodeToString(sum[:6])
}

func isPrivatePeerURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".local") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate()
	}
	return false
}

// runExternalHubScanner probes active private-LAN neighbors from the ARP cache every 30s
// for Project NOMAD (:8080 / :8090), Kiwix-Serve (:8090), and Calibre-Web/OPDS (:8083).
func (s *Server) runExternalHubScanner(ctx context.Context) {
	scanOnce := func() {
		if !s.isPeerDiscoverable() {
			return
		}
		ownIPs := localScannerIPSet()
		arp := readARPTable(ctx)
		var ips []string
		for ip := range arp {
			if ownIPs[ip] {
				continue
			}
			parsed := net.ParseIP(ip)
			if parsed != nil && isPrivateIPv4(parsed) {
				ips = append(ips, ip)
			}
		}
		sort.Strings(ips)
		if len(ips) > 32 {
			ips = ips[:32]
		}
		if len(ips) == 0 {
			return
		}
		probePorts := []int{8080, 8090, 8083}
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		dialer := &net.Dialer{Timeout: 300 * time.Millisecond}
		for _, ip := range ips {
			for _, port := range probePorts {
				if ctx.Err() != nil {
					return
				}
				wg.Add(1)
				go func(targetIP string, targetPort int) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(targetIP, strconv.Itoa(targetPort)))
					if err != nil {
						return
					}
					_ = conn.Close()
					base := fmt.Sprintf("http://%s:%d", targetIP, targetPort)
					if s.hasKnownPeerType(base, "ark") {
						return
					}
					if view, ok := s.probeAnyPeerHub(ctx, base); ok && view.ID != s.instanceID {
						if view.PeerType != "ark" && s.hasKnownPeerType(view.BaseURL, "ark") {
							return
						}
						s.discoveredPeers.Store(view.ID, discoveredPeerRecord{
							InstanceID:     view.ID,
							Name:           view.Name,
							PeerType:       view.PeerType,
							BaseURL:        view.BaseURL,
							AllowDownloads: view.AllowDownloads,
							LastSeen:       time.Now(),
						})
					}
				}(ip, port)
			}
		}
		wg.Wait()
	}

	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			scanOnce()
			timer.Reset(30 * time.Second)
		}
	}
}

type opdsAtomFeed struct {
	Title   string          `xml:"title"`
	Entries []opdsAtomEntry `xml:"entry"`
}

type opdsAtomEntry struct {
	Title   string         `xml:"title"`
	Summary string         `xml:"summary"`
	Updated string         `xml:"updated"`
	Name    string         `xml:"name"`
	Links   []opdsAtomLink `xml:"link"`
}

type opdsAtomLink struct {
	Rel    string `xml:"rel,attr"`
	Type   string `xml:"type,attr"`
	Href   string `xml:"href,attr"`
	Length int64  `xml:"length,attr"`
}

func parseOPDSCatalogXML(raw []byte, defaultCat string) (string, []PeerCatalogItem, bool) {
	var feed opdsAtomFeed
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return "", nil, false
	}
	if len(feed.Entries) == 0 && strings.TrimSpace(feed.Title) == "" {
		return "", nil, false
	}
	seenOpen := make(map[string]bool, len(feed.Entries))
	items := make([]PeerCatalogItem, 0, len(feed.Entries))
	for _, e := range feed.Entries {
		title := strings.TrimSpace(e.Title)
		if title == "" {
			continue
		}
		var openURL, iconURL string
		var sizeBytes int64
		for _, l := range e.Links {
			href := strings.TrimSpace(l.Href)
			if href == "" {
				continue
			}
			// Keep only relative paths on the same peer host (prevents external redirects/SSRF).
			if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
				if u, err := url.Parse(href); err == nil {
					href = u.RequestURI()
				} else {
					continue
				}
			}
			if !strings.HasPrefix(href, "/") {
				href = "/" + href
			}
			lowRel := strings.ToLower(l.Rel)
			lowType := strings.ToLower(l.Type)
			if strings.Contains(lowRel, "image") || strings.Contains(lowRel, "thumbnail") || strings.HasPrefix(lowType, "image/") {
				if iconURL == "" {
					iconURL = href
				}
				continue
			}
			// Skip OPDS navigation subsection feeds (Atom XML) — they aren't playable/viewable items.
			if strings.Contains(lowRel, "subsection") || strings.Contains(lowType, "application/atom+xml") || strings.Contains(lowType, "opensearchdescription") {
				continue
			}
			if openURL == "" && (strings.Contains(lowType, "text/html") || strings.Contains(lowRel, "acquisition") || strings.HasPrefix(href, "/content/") || strings.HasPrefix(href, "/opds/files/")) {
				openURL = href
				if l.Length > 0 {
					sizeBytes = l.Length
				}
			}
		}
		if openURL == "" || seenOpen[openURL] {
			continue
		}
		seenOpen[openURL] = true
		dateStr := strings.TrimSpace(e.Updated)
		if len(dateStr) >= 10 {
			dateStr = dateStr[:10]
		}
		sizeStr := "Remote"
		if sizeBytes > 0 {
			sizeStr = formatHumanBytes(sizeBytes)
		}
		items = append(items, PeerCatalogItem{
			Title:       title,
			Description: strings.TrimSpace(e.Summary),
			Category:    defaultCat,
			Size:        sizeStr,
			SizeBytes:   sizeBytes,
			Date:        dateStr,
			FileName:    strings.TrimSpace(e.Name),
			OpenURL:     openURL,
			IconURL:     iconURL,
		})
	}
	return strings.TrimSpace(feed.Title), items, len(items) > 0
}

func (s *Server) fetchOPDSPeer(ctx context.Context, base, peerType, labelPrefix string, paths []string) (PeerLibraryView, bool) {
	normBase := strings.TrimRight(base, "/")
	for _, p := range paths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, normBase+p, nil)
		if err != nil {
			continue
		}
		resp, err := sharedLANPeerClient.Do(req)
		if err != nil {
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		// Never treat an Ark node's own /opds feed as a generic OPDS peer.
		if peerType == "opds" {
			lowBody := strings.ToLower(string(body))
			if strings.Contains(lowBody, "/opds/all") || strings.Contains(lowBody, "/opds/files/") || strings.Contains(lowBody, "— opds catalog") {
				return PeerLibraryView{}, false
			}
		}
		defaultCat := "Library"
		if peerType == "kiwix" || peerType == "nomad" {
			defaultCat = "ZIM"
		} else if peerType == "opds" {
			defaultCat = "Books"
		}
		feedTitle, items, ok := parseOPDSCatalogXML(body, defaultCat)
		if !ok {
			continue
		}
		name := feedTitle
		if name == "" {
			if u, uerr := url.Parse(normBase); uerr == nil {
				name = labelPrefix + " (" + u.Hostname() + ")"
			} else {
				name = labelPrefix
			}
		} else if labelPrefix != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(labelPrefix)) {
			name = labelPrefix + " — " + name
		}
		return PeerLibraryView{
			ID:             stablePeerID(peerType, normBase),
			Name:           name,
			PeerType:       peerType,
			BaseURL:        normBase,
			AllowDownloads: false,
			Items:          items,
		}, true
	}
	return PeerLibraryView{}, false
}

func (s *Server) hasKnownPeerType(base, peerType string) bool {
	norm := strings.TrimRight(strings.TrimSpace(base), "/")
	if norm == "" {
		return false
	}
	cutoff := time.Now().Add(-peerStaleTTL)
	found := false
	s.discoveredPeers.Range(func(_, v any) bool {
		if rec, ok := v.(discoveredPeerRecord); ok && rec.LastSeen.After(cutoff) && strings.EqualFold(strings.TrimRight(rec.BaseURL, "/"), norm) && rec.PeerType == peerType {
			found = true
			return false
		}
		return true
	})
	return found
}

func peerTypePriority(t string) int {
	switch t {
	case "ark":
		return 4
	case "nomad":
		return 3
	case "kiwix":
		return 2
	case "opds":
		return 1
	default:
		return 0
	}
}

// probeAnyPeerHub queries a private-LAN peer URL and detects Ark, Project NOMAD,
// Kiwix-Serve / IIAB, or generic OPDS servers automatically.
func (s *Server) probeAnyPeerHub(ctx context.Context, base string) (PeerLibraryView, bool) {
	normBase := strings.TrimRight(strings.TrimSpace(base), "/")
	if !isPrivatePeerURL(normBase) {
		return PeerLibraryView{}, false
	}

	knownArk := s.hasKnownPeerType(normBase, "ark")

	// 1. Native Ark Peer (/api/peers/catalog)
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, normBase+"/api/peers/catalog", nil); err == nil {
		if resp, err := sharedLANPeerClient.Do(req); err == nil {
			var catResp PeerCatalogResponse
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&catResp)
			_ = resp.Body.Close()
			// Respect an Ark node's discoverable=false opt-out; never fall through to its OPDS feed.
			if resp.StatusCode == http.StatusForbidden {
				return PeerLibraryView{}, false
			}
			if resp.StatusCode == http.StatusOK && decErr == nil && (catResp.ID != "" || catResp.OK) {
				if !catResp.OK || !catResp.Discoverable || catResp.ID == s.instanceID {
					return PeerLibraryView{}, false
				}
				name := strings.TrimSpace(catResp.Name)
				if name == "" {
					name = normBase
				}
				return PeerLibraryView{
					ID:             catResp.ID,
					Name:           name,
					PeerType:       "ark",
					BaseURL:        normBase,
					AllowDownloads: catResp.AllowDownloads,
					Items:          catResp.Items,
				}, true
			}
		}
	}
	// Never downgrade a known Ark peer to NOMAD/Kiwix/OPDS on a transient timeout.
	if knownArk {
		return PeerLibraryView{}, false
	}

	// 2. Project NOMAD Command Center (GET /api/health -> {"status":"ok"}) + companion Kiwix (:8090)
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, normBase+"/api/health", nil); err == nil {
		if resp, err := sharedLANPeerClient.Do(req); err == nil {
			var health struct {
				Status  string `json:"status"`
				App     string `json:"app"`
				Service string `json:"service"`
			}
			decErr := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&health)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil && strings.EqualFold(health.Status, "ok") {
				if u, uerr := url.Parse(normBase); uerr == nil && u.Hostname() != "" {
					kiwixBase := "http://" + u.Hostname() + ":8090"
					if view, ok := s.fetchOPDSPeer(ctx, kiwixBase, "nomad", "NOMAD", []string{"/catalog/v2/entries?count=200", "/catalog/v2/entries"}); ok {
						return view, true
					}
					// Even if Kiwix has no ZIMs yet, expose the NOMAD hub entry itself.
					return PeerLibraryView{
						ID:             stablePeerID("nomad", normBase),
						Name:           "NOMAD (" + u.Hostname() + ")",
						PeerType:       "nomad",
						BaseURL:        normBase,
						AllowDownloads: false,
						Items: []PeerCatalogItem{{
							Title:       "NOMAD Command Center",
							Description: "Project NOMAD offline knowledge server on " + u.Hostname(),
							Category:    "Hub",
							Size:        "LAN Hub",
							OpenURL:     normBase + "/",
						}},
					}, true
				}
			}
		}
	}

	// 3. Kiwix-Serve / IIAB (/catalog/v2/entries)
	if view, ok := s.fetchOPDSPeer(ctx, normBase, "kiwix", "Kiwix", []string{"/catalog/v2/entries?count=200", "/catalog/v2/entries", "/kiwix/catalog/v2/entries"}); ok {
		return view, true
	}

	// 4. Generic OPDS / Calibre-Web (/opds)
	if view, ok := s.fetchOPDSPeer(ctx, normBase, "opds", "OPDS", []string{"/opds", "/opds/root.xml"}); ok {
		return view, true
	}

	return PeerLibraryView{}, false
}

func (s *Server) runPeerListener(ctx context.Context) {
	pc, err := net.ListenPacket("udp4", fmt.Sprintf(":%d", peerDiscoveryPort))
	if err != nil {
		log.Printf("[Ark] Peer UDP listener unavailable on :%d (%v); manual peers still active", peerDiscoveryPort, err)
		return
	}
	defer pc.Close()
	go func() {
		<-ctx.Done()
		_ = pc.Close()
	}()

	buf := make([]byte, 2048)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		var b peerBeacon
		if err := json.Unmarshal(buf[:n], &b); err != nil {
			continue
		}
		if b.Magic != peerBeaconMagic || b.InstanceID == "" || b.InstanceID == s.instanceID {
			continue
		}
		udpAddr, ok := addr.(*net.UDPAddr)
		if !ok || udpAddr.IP == nil || udpAddr.IP.IsLoopback() {
			continue
		}
		port := strings.TrimSpace(b.Port)
		if port == "" {
			port = "8080"
		}
		baseURL := fmt.Sprintf("http://%s:%s", udpAddr.IP.String(), port)
		name := strings.TrimSpace(b.Name)
		if name == "" {
			name = udpAddr.IP.String()
		}
		s.discoveredPeers.Store(baseURL, discoveredPeerRecord{
			InstanceID:     b.InstanceID,
			Name:           name,
			BaseURL:        baseURL,
			AllowDownloads: b.AllowDownloads,
			LastSeen:       time.Now(),
		})
		s.peerByID.Store(b.InstanceID, baseURL)
	}
}

func (s *Server) runPeerBroadcaster(ctx context.Context) {
	sendOnce := func() {
		// Prune stale UDP peers
		cutoff := time.Now().Add(-peerStaleTTL)
		s.discoveredPeers.Range(func(k, v any) bool {
			if rec, ok := v.(discoveredPeerRecord); ok && rec.LastSeen.Before(cutoff) {
				s.discoveredPeers.Delete(k)
			}
			return true
		})

		if !s.isPeerDiscoverable() {
			return
		}
		payload, err := json.Marshal(peerBeacon{
			Magic:          peerBeaconMagic,
			InstanceID:     s.instanceID,
			Name:           s.peerDisplayName(),
			Port:           s.listenPort(),
			AllowDownloads: s.isPeerDownloadsAllowed(),
		})
		if err != nil {
			return
		}
		for _, dst := range lanBroadcastAddrs(peerDiscoveryPort) {
			conn, err := net.DialUDP("udp4", nil, dst)
			if err != nil {
				continue
			}
			_, _ = conn.Write(payload)
			_ = conn.Close()
		}
	}

	sendOnce()
	ticker := time.NewTicker(peerBeaconInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sendOnce()
		}
	}
}

func lanBroadcastAddrs(port int) []*net.UDPAddr {
	seen := map[string]bool{}
	var out []*net.UDPAddr
	add := func(ip net.IP) {
		ip4 := ip.To4()
		if ip4 == nil {
			return
		}
		key := ip4.String()
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, &net.UDPAddr{IP: ip4, Port: port})
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagBroadcast == 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok || ipNet.IP == nil {
					continue
				}
				ip4 := ipNet.IP.To4()
				if ip4 == nil || len(ipNet.Mask) != 4 {
					continue
				}
				bcast := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					bcast[i] = ip4[i] | ^ipNet.Mask[i]
				}
				add(bcast)
			}
		}
	}
	add(net.IPv4bcast)
	return out
}

func validatePeerRelPath(raw string) (subdir string, cleanRel string, ok bool) {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")), "/")
	if cleaned == "" || strings.Contains(cleaned, "..") {
		return "", "", false
	}
	if strings.HasPrefix(cleaned, "media/library/") {
		rest := strings.TrimPrefix(cleaned, "media/library/")
		if cleanRest, ok := cleanMediaLibraryRel(rest); ok {
			return "media/library", "media/library/" + cleanRest, true
		}
		return "", "", false
	}
	for _, prefix := range []string{"zim/", "media/docs/", "media/video/", "media/music/"} {
		if strings.HasPrefix(cleaned, prefix) {
			rest := strings.TrimPrefix(cleaned, prefix)
			if rest == "" || strings.Contains(rest, "/") || rest == "." || rest == ".." {
				return "", "", false
			}
			return strings.TrimSuffix(prefix, "/"), cleaned, true
		}
	}
	return "", "", false
}

func (s *Server) handleAPIPeersCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isPeerDiscoverable() {
		writeJSON(w, http.StatusForbidden, PeerCatalogResponse{
			OK:           false,
			Discoverable: false,
		})
		return
	}

	rawItems := s.scanDiskLibraryItems("", "")
	// Replace top-level folder tiles with nested files (skipping root media/library/ items to avoid duplicating walkAllAddedMediaFiles).
	expanded := make([]LibraryItemView, 0, len(rawItems))
	for _, it := range rawItems {
		if it.IsFolder || strings.HasPrefix(it.RelPath, "media/library/") {
			continue
		}
		expanded = append(expanded, it)
	}
	expanded = append(expanded, s.walkAllAddedMediaFiles()...)
	seenRel := make(map[string]bool, len(expanded))
	items := make([]PeerCatalogItem, 0, len(expanded))
	for _, it := range expanded {
		if _, cleanRel, ok := validatePeerRelPath(it.RelPath); ok {
			key := strings.ToLower(cleanRel)
			if seenRel[key] {
				continue
			}
			seenRel[key] = true
			var sz int64
			if st, err := os.Stat(filepath.Join(s.dataDir, filepath.FromSlash(cleanRel))); err == nil {
				sz = st.Size()
			}
			items = append(items, PeerCatalogItem{
				Title:       it.Title,
				Description: it.Description,
				Category:    it.Category,
				Size:        it.Size,
				SizeBytes:   sz,
				Date:        it.Date,
				RelPath:     cleanRel,
				FileName:    it.FileName,
				OpenURL:     it.OpenURL,
				IconURL:     it.IconURL,
				Stem:        it.Stem,
			})
		}
	}

	writeJSON(w, http.StatusOK, PeerCatalogResponse{
		OK:             true,
		Discoverable:   true,
		ID:             s.instanceID,
		Name:           s.peerDisplayName(),
		AllowDownloads: s.isPeerDownloadsAllowed(),
		Items:          items,
	})
}

func (s *Server) handleAPIPeersDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isPeerDiscoverable() || !s.isPeerDownloadsAllowed() {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok":    false,
			"error": "peer downloads are disabled on this Ark instance",
		})
		return
	}
	_, cleanRel, ok := validatePeerRelPath(r.URL.Query().Get("rel"))
	if !ok {
		http.Error(w, "Invalid item path", http.StatusBadRequest)
		return
	}
	fullPath := filepath.Join(s.dataDir, filepath.FromSlash(cleanRel))
	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(cleanRel)}))
	http.ServeContent(w, r, filepath.Base(cleanRel), info.ModTime(), f)
}

func (s *Server) handleAPIPeersList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	cat := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("cat")))

	candidates := make(map[string]bool)
	cutoff := time.Now().Add(-peerStaleTTL)
	s.discoveredPeers.Range(func(k, v any) bool {
		if rec, ok := v.(discoveredPeerRecord); ok {
			if rec.LastSeen.After(cutoff) && rec.BaseURL != "" {
				candidates[rec.BaseURL] = true
			}
		}
		return true
	})
	for _, manual := range s.parseManualPeerHosts() {
		candidates[manual] = true
	}

	if len(candidates) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peers": []PeerLibraryView{}})
		return
	}

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		peers []PeerLibraryView
	)
	byID := make(map[string]PeerLibraryView)
	byBase := make(map[string]string) // normalized baseURL -> winning peer ID
	nomadHosts := make(map[string]bool)
	for baseURL := range candidates {
		wg.Add(1)
		go func(base string) {
			defer wg.Done()
			view, ok := s.probeAnyPeerHub(r.Context(), base)
			if !ok || view.ID == s.instanceID || len(view.Items) == 0 {
				return
			}

			filtered := make([]PeerCatalogItem, 0, len(view.Items))
			for _, it := range view.Items {
				if cat != "" && cat != "all" && !strings.EqualFold(it.Category, cat) {
					continue
				}
				if q != "" && !strings.Contains(strings.ToLower(it.Title+" "+it.Description+" "+it.FileName+" "+it.Category), q) {
					continue
				}
				filtered = append(filtered, it)
			}
			if len(filtered) == 0 {
				return
			}
			view.Items = filtered
			normBase := strings.ToLower(strings.TrimRight(view.BaseURL, "/"))
			mu.Lock()
			if prevID, exists := byBase[normBase]; exists {
				if peerTypePriority(view.PeerType) <= peerTypePriority(byID[prevID].PeerType) {
					mu.Unlock()
					return
				}
				delete(byID, prevID)
			}
			byBase[normBase] = view.ID
			byID[view.ID] = view
			if view.PeerType == "nomad" {
				if u, uerr := url.Parse(view.BaseURL); uerr == nil && u.Hostname() != "" {
					nomadHosts[strings.ToLower(u.Hostname())] = true
				}
			}
			mu.Unlock()
			s.peerByID.Store(view.ID, view.BaseURL)
		}(baseURL)
	}
	wg.Wait()

	// Drop companion Kiwix (:8090) entries when the same host is already represented as a NOMAD hub.
	for _, view := range byID {
		if view.PeerType == "kiwix" {
			if u, uerr := url.Parse(view.BaseURL); uerr == nil && nomadHosts[strings.ToLower(u.Hostname())] {
				continue
			}
		}
		peers = append(peers, view)
	}

	sort.Slice(peers, func(i, j int) bool {
		ni := strings.ToLower(peers[i].Name)
		nj := strings.ToLower(peers[j].Name)
		if ni != nj {
			return ni < nj
		}
		return peers[i].BaseURL < peers[j].BaseURL
	})
	if peers == nil {
		peers = []PeerLibraryView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "peers": peers})
}

func (s *Server) handleAPIPeersPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.queue == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "job queue unavailable"})
		return
	}

	peerBase := strings.TrimRight(strings.TrimSpace(r.FormValue("peer_base_url")), "/")
	relRaw := strings.TrimSpace(r.FormValue("rel_path"))
	title := strings.TrimSpace(r.FormValue("title"))
	sizeBytes, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("size_bytes")), 10, 64)

	if (!strings.HasPrefix(peerBase, "http://") && !strings.HasPrefix(peerBase, "https://")) || relRaw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "peer_base_url and rel_path are required"})
		return
	}
	if !s.isKnownPeerBaseURL(peerBase) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "forbidden: peer_base_url is not a discovered or configured Ark peer"})
		return
	}
	subdir, cleanRel, ok := validatePeerRelPath(relRaw)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid rel_path"})
		return
	}

	fileName := filepath.Base(cleanRel)
	destPath := filepath.Join(s.dataDir, filepath.FromSlash(cleanRel))
	if st, err := os.Stat(destPath); err == nil && !st.IsDir() {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"skipped": true,
			"msg":     "Already installed locally: " + fileName,
		})
		return
	}

	downloadURL := peerBase + "/api/peers/download?rel=" + url.QueryEscape(cleanRel)
	metaJSON, _ := json.Marshal(jobs.JobMetadata{
		OutputDir: filepath.Join(s.dataDir, filepath.FromSlash(subdir)),
		FileName:  fileName,
	})
	job := &jobs.Job{
		ID:         fmt.Sprintf("peer-%d", time.Now().UnixNano()),
		Type:       jobs.TypeDownload,
		Target:     downloadURL,
		Status:     jobs.StatusPending,
		TotalBytes: sizeBytes,
		Metadata:   string(metaJSON),
	}
	if err := s.queue.Submit(r.Context(), job); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	label := title
	if label == "" {
		label = fileName
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"job_id": job.ID,
		"msg":    "Queued download from peer: " + label,
	})
}

func (s *Server) isKnownPeerBaseURL(baseURL string) bool {
	norm := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if norm == "" {
		return false
	}
	found := false
	s.discoveredPeers.Range(func(_, v any) bool {
		if rec, ok := v.(discoveredPeerRecord); ok && strings.TrimRight(rec.BaseURL, "/") == norm {
			found = true
			return false
		}
		return true
	})
	if found {
		return true
	}
	s.peerByID.Range(func(_, v any) bool {
		if b, ok := v.(string); ok && strings.TrimRight(b, "/") == norm {
			found = true
			return false
		}
		return true
	})
	if found {
		return true
	}
	for _, m := range s.parseManualPeerHosts() {
		if strings.TrimRight(m, "/") == norm {
			return true
		}
	}
	return false
}

func isAllowedPeerProxyPath(targetPath string) bool {
	cleaned := path.Clean("/" + targetPath)
	for _, allowed := range []string{
		"/read/zim/", "/media/", "/view/media/", "/api/media/stream/", "/api/library/icon", "/api/zim/", "/api/reader/", "/static/",
		"/content/", "/catalog/", "/opds", "/skin/", "/catch/", "/meta", "/raw/", "/kiwix/",
	} {
		if strings.HasPrefix(cleaned, allowed) {
			return true
		}
	}
	return false
}

func (s *Server) resolvePeerBaseByID(peerID string) (string, bool) {
	if v, ok := s.peerByID.Load(peerID); ok {
		if base, ok2 := v.(string); ok2 && base != "" {
			return base, true
		}
	}
	var found string
	s.discoveredPeers.Range(func(_, v any) bool {
		if rec, ok := v.(discoveredPeerRecord); ok && rec.InstanceID == peerID && rec.BaseURL != "" {
			found = rec.BaseURL
			return false
		}
		return true
	})
	if found != "" {
		s.peerByID.Store(peerID, found)
		return found, true
	}
	return "", false
}

func (s *Server) resolvePeerRecordByID(peerID string) (discoveredPeerRecord, bool) {
	var found discoveredPeerRecord
	s.discoveredPeers.Range(func(_, v any) bool {
		if rec, ok := v.(discoveredPeerRecord); ok && rec.InstanceID == peerID && rec.BaseURL != "" {
			found = rec
			return false
		}
		return true
	})
	if found.BaseURL != "" {
		s.peerByID.Store(peerID, found.BaseURL)
		return found, true
	}
	if base, ok := s.resolvePeerBaseByID(peerID); ok {
		return discoveredPeerRecord{InstanceID: peerID, BaseURL: base, Name: base}, true
	}
	return discoveredPeerRecord{}, false
}

// replaceServerTheme swaps any injected `var SERVER_THEME = "...";` in proxied peer ZIM HTML
// so the reader always adopts the local host's saved theme instead of the remote peer's theme.
func replaceServerTheme(body []byte, localTheme string) []byte {
	const needle = `var SERVER_THEME = "`
	idx := bytes.Index(body, []byte(needle))
	if idx < 0 {
		return body
	}
	start := idx + len(needle)
	end := bytes.IndexByte(body[start:], '"')
	if end < 0 || end > 32 {
		return body
	}
	var out bytes.Buffer
	out.Grow(len(body) + len(localTheme))
	out.Write(body[:start])
	out.WriteString(validReaderTheme(localTheme))
	out.Write(body[start+end:])
	return out.Bytes()
}

// handlePeerView keeps peer Library items inside the local host's layout shell (preserving
// the host's theme, sidebar, System/Settings tabs, and access permissions).
func (s *Server) handlePeerView(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/peer-view/")
	peerID, rest, hasSlash := strings.Cut(trimmed, "/")
	if peerID == "" {
		http.NotFound(w, r)
		return
	}
	if decoded, err := url.PathUnescape(peerID); err == nil && decoded != "" {
		peerID = decoded
	}
	rec, ok := s.resolvePeerRecordByID(peerID)
	if !ok {
		http.Error(w, "Peer Ark instance is not currently reachable.", http.StatusBadGateway)
		return
	}
	peerName := strings.TrimSpace(rec.Name)
	if peerName == "" {
		peerName = rec.BaseURL
	}
	peerPrefix := "/peer/" + url.PathEscape(peerID)

	// External HTTP(S) peer link (e.g. NOMAD): embed only if scheme+host match this discovered peer.
	if rawExt := strings.TrimSpace(r.URL.Query().Get("url")); rawExt != "" {
		extURL, err := url.Parse(rawExt)
		peerBase, berr := url.Parse(rec.BaseURL)
		if err != nil || berr != nil || (extURL.Scheme != "http" && extURL.Scheme != "https") || !strings.EqualFold(extURL.Host, peerBase.Host) {
			http.Error(w, "Forbidden: URL does not match discovered peer.", http.StatusForbidden)
			return
		}
		title := strings.TrimSpace(r.URL.Query().Get("title"))
		if title == "" {
			title = peerName
		}
		viewData := &MediaViewerData{
			Title:        title,
			FileName:     title,
			ParentURL:    "/library",
			ParentLabel:  "Library",
			StreamURL:    extURL.String(),
			Kind:         "iframe",
			Category:     strings.ToUpper(rec.PeerType),
			PeerName:     peerName,
			IsAdmin:      s.isAdminRequest(r),
			HideDownload: true,
		}
		s.render(w, r, "media_viewer.html", PageData{
			Title:       title,
			ActiveNav:   "library",
			IsAdmin:     s.isAdminRequest(r),
			MediaViewer: viewData,
		})
		return
	}

	if !hasSlash || rest == "" {
		http.Redirect(w, r, "/library", http.StatusSeeOther)
		return
	}
	cleanRest := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rest, "\\", "/")), "/")
	if strings.HasSuffix(rest, "/") && cleanRest != "" && !strings.HasSuffix(cleanRest, "/") {
		cleanRest += "/"
	}
	if cleanRest == "" || strings.HasPrefix(cleanRest, ".") {
		http.NotFound(w, r)
		return
	}
	for _, seg := range strings.Split(strings.TrimSuffix(cleanRest, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			http.NotFound(w, r)
			return
		}
	}

	// Peer media files render natively inside local media_viewer.html (streaming raw bytes via /peer/<id>/media/...).
	if strings.HasPrefix(cleanRest, "media/") {
		mediaRel := strings.TrimPrefix(cleanRest, "media/")
		name := path.Base(cleanRest)
		kind, category := classifyMediaKind(name)
		ext := strings.ToLower(filepath.Ext(name))
		streamURL := peerPrefix + "/media/" + encodeMediaRel(mediaRel)
		probeURL := ""
		transcodeURL := ""
		transcodeAltURL := ""
		if ext == ".mkv" {
			peerTranscode := peerPrefix + "/api/media/stream/" + encodeMediaRel(mediaRel)
			if ff := resolveBestFFmpeg(); ff.ffmpegPath != "" {
				probeURL = "/api/media/probe?kind=peer&peer=" + url.QueryEscape(peerID) + "&path=" + url.QueryEscape(mediaRel)
				transcodeURL = "/api/media/peer-stream/" + url.PathEscape(peerID) + "/" + encodeMediaRel(mediaRel)
				transcodeAltURL = peerTranscode
				peerRaw := strings.TrimRight(rec.BaseURL, "/") + "/media/" + encodeMediaRel(mediaRel)
				go func(info ffmpegInfo, target string) {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					cachedProbeVideoInfo(ctx, info, target)
				}(ff, peerRaw)
			} else {
				transcodeURL = peerTranscode
			}
		}
		var textContent string
		truncated := false
		if kind == "text" {
			fetchURL := strings.TrimRight(rec.BaseURL, "/") + "/media/" + encodeMediaRel(mediaRel)
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
			if rerr == nil {
				client := &http.Client{Transport: sharedLANPeerTransport, Timeout: 10 * time.Second}
				if resp, derr := client.Do(req); derr == nil {
					if resp.StatusCode == http.StatusOK {
						buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxTextViewerBytes+1))
						if len(buf) > maxTextViewerBytes {
							buf = buf[:maxTextViewerBytes]
							truncated = true
						}
						textContent = string(buf)
					}
					_ = resp.Body.Close()
				}
			}
			cancel()
		}
		viewData := &MediaViewerData{
			Title:        name,
			FileName:     name,
			RelPath:      cleanRest,
			ParentURL:    "/library",
			ParentLabel:  "Library",
			StreamURL:       streamURL,
			ProbeURL:        probeURL,
			TranscodeURL:    transcodeURL,
			TranscodeAltURL: transcodeAltURL,
			Kind:            kind,
			Category:     category,
			Ext:          strings.TrimPrefix(ext, "."),
			TextContent:  textContent,
			Truncated:    truncated,
			IsAdmin:      s.isAdminRequest(r),
			PeerName:     peerName,
		}
		s.render(w, r, "media_viewer.html", PageData{
			Title:       name,
			ActiveNav:   "library",
			IsAdmin:     s.isAdminRequest(r),
			MediaViewer: viewData,
		})
		return
	}

	// Peer ZIM readers (and other allowed read-only peer paths) render inside our local layout iframe.
	targetPath := "/" + cleanRest
	if !isAllowedPeerProxyPath(targetPath) {
		http.Error(w, "Forbidden: path not permitted.", http.StatusForbidden)
		return
	}
	iframeSrc := peerPrefix + targetPath
	if r.URL.RawQuery != "" {
		iframeSrc += "?" + r.URL.RawQuery
	}
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" {
		title = path.Base(cleanRest)
		if title == "" || title == "." || title == "zim" {
			title = peerName
		}
	}
	cat := "ZIM"
	if !strings.HasPrefix(cleanRest, "read/zim/") {
		cat = "Peer"
	}
	viewData := &MediaViewerData{
		Title:        title,
		FileName:     title,
		ParentURL:    "/library",
		ParentLabel:  "Library",
		StreamURL:    iframeSrc,
		Kind:         "iframe",
		Category:     cat,
		PeerName:     peerName,
		IsAdmin:      s.isAdminRequest(r),
		HideDownload: true,
	}
	s.render(w, r, "media_viewer.html", PageData{
		Title:       title,
		ActiveNav:   "library",
		IsAdmin:     s.isAdminRequest(r),
		MediaViewer: viewData,
	})
}

func (s *Server) handlePeerProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/peer/")
	peerID, rest, hasSlash := strings.Cut(trimmed, "/")
	if peerID == "" {
		http.NotFound(w, r)
		return
	}
	if decoded, err := url.PathUnescape(peerID); err == nil && decoded != "" {
		peerID = decoded
	}
	targetPath := "/"
	if hasSlash {
		targetPath = "/" + rest
	}
	if !isAllowedPeerProxyPath(targetPath) {
		http.Error(w, "Forbidden: path not permitted through peer proxy.", http.StatusForbidden)
		return
	}
	cleanTargetPath := path.Clean(targetPath)
	if strings.HasSuffix(targetPath, "/") && cleanTargetPath != "/" && !strings.HasSuffix(cleanTargetPath, "/") {
		cleanTargetPath += "/"
	}
	// Keep any direct/bookmarked /peer/<id>/view/media/... links inside the local host shell.
	if strings.HasPrefix(cleanTargetPath, "/view/media/") {
		mediaRel := strings.TrimPrefix(cleanTargetPath, "/view/media/")
		http.Redirect(w, r, "/peer-view/"+url.PathEscape(peerID)+"/media/"+encodeMediaRel(mediaRel), http.StatusFound)
		return
	}
	baseURL, ok := s.resolvePeerBaseByID(peerID)
	if !ok {
		http.Error(w, "Peer Ark instance is not currently reachable.", http.StatusBadGateway)
		return
	}
	target, err := url.Parse(baseURL)
	if err != nil {
		http.Error(w, "Invalid peer URL", http.StatusBadGateway)
		return
	}
	prefix := "/peer/" + url.PathEscape(peerID)
	localViewPrefix := "/peer-view/" + url.PathEscape(peerID) + "/media/"
	localTheme := s.getSavedReaderTheme()

	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = sharedLANPeerTransport
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.URL.Scheme = target.Scheme
		req.URL.Host = target.Host
		req.URL.Path = cleanTargetPath
		req.URL.RawPath = ""
		req.URL.RawQuery = r.URL.RawQuery
		req.Host = target.Host
		req.Header.Del("Accept-Encoding")
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		if loc := resp.Header.Get("Location"); loc != "" {
			if strings.HasPrefix(loc, baseURL+"/") {
				loc = strings.TrimPrefix(loc, baseURL)
			}
			if strings.HasPrefix(loc, "/view/media/") {
				resp.Header.Set("Location", localViewPrefix+strings.TrimPrefix(loc, "/view/media/"))
			} else if strings.HasPrefix(loc, "/read/zim/") || strings.HasPrefix(loc, "/media/") || strings.HasPrefix(loc, "/api/") {
				resp.Header.Set("Location", prefix+loc)
			}
		}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.HasSuffix(strings.ToLower(cleanTargetPath), ".mkv") && (ct == "" || strings.Contains(ct, "octet-stream")) {
			resp.Header.Set("Content-Type", "video/x-matroska")
			ct = "video/x-matroska"
		}
		if strings.Contains(ct, "text/html") && resp.Body != nil {
			// Cap buffered HTML to 4 MB to avoid unbounded RAM growth from large peer pages.
			const maxPeerHTML = 4 << 20
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerHTML+1))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if len(body) <= maxPeerHTML {
				body = bytes.ReplaceAll(body, []byte(`"/view/media/`), []byte(`"`+localViewPrefix))
				body = bytes.ReplaceAll(body, []byte(`'/view/media/`), []byte(`'`+localViewPrefix))
				for _, p := range []string{"/read/zim/", "/media/", "/api/media/stream/", "/api/zim/", "/api/library/", "/api/reader/"} {
					body = bytes.ReplaceAll(body, []byte(`"`+p), []byte(`"`+prefix+p))
					body = bytes.ReplaceAll(body, []byte(`'`+p), []byte(`'`+prefix+p))
				}
				// Apply the local host's saved reader theme inside proxied ZIM pages.
				body = replaceServerTheme(body, localTheme)
				// Exit the iframe cleanly when clicking back to /library inside a proxied ZIM reader.
				body = bytes.ReplaceAll(body, []byte(`href="/library"`), []byte(`target="_top" href="/library"`))
				body = bytes.ReplaceAll(body, []byte(`href='/library'`), []byte(`target="_top" href='/library'`))
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		return nil
	}
	proxy.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(rw, "Peer Ark instance unreachable.", http.StatusBadGateway)
	}
	proxy.ServeHTTP(w, r)
}
