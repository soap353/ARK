// Package tlsutil provides zero-dependency TLS management for Ark:
//   - Self-signed fallback certs covering localhost and LAN IPv4 addresses.
//   - Let's Encrypt DNS-01 certificates via DuckDNS (no port forwarding, no device cert installs).
//   - Single-port HTTP/HTTPS multiplexing with instant live toggle.
package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultACMEDirURL = "https://acme-v02.api.letsencrypt.org/directory"
	defaultDuckURL    = "https://www.duckdns.org/update"
)

var duckSubRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Status describes the live HTTPS/TLS state for Settings UI and API.
type Status struct {
	Enabled   bool   `json:"enabled"`
	Mode      string `json:"mode"` // "off", "letsencrypt", "self-signed"
	Domain    string `json:"domain"`
	ExpiresAt string `json:"expires_at"`
	DaysLeft  int    `json:"days_left"`
	LastError string `json:"last_error"`
	Renewing  bool   `json:"renewing"`
	LANIP     string `json:"lan_ip"`
}

// Manager owns Ark's TLS certificates and live HTTPS toggle state.
type Manager struct {
	dir         string
	mu          sync.RWMutex
	enabled     bool
	domain      string
	leCert      *tls.Certificate
	leLeaf      *x509.Certificate
	selfCert    *tls.Certificate
	selfLeaf    *x509.Certificate
	lastErr     string
	renewing    bool
	acmeDirURL  string
	duckBaseURL string
	skipDNSWait bool
}

// NewManager loads any cached certificates from <dataDir>/tls.
func NewManager(dataDir string) *Manager {
	dir := ""
	if strings.TrimSpace(dataDir) != "" {
		dir = filepath.Join(dataDir, "tls")
		_ = os.MkdirAll(dir, 0o700)
	}
	m := &Manager{
		dir:         dir,
		acmeDirURL:  defaultACMEDirURL,
		duckBaseURL: defaultDuckURL,
	}
	m.loadCachedCerts()
	return m
}

func (m *Manager) loadCachedCerts() {
	if m.dir == "" {
		return
	}
	if cert, leaf, err := loadKeyPair(filepath.Join(m.dir, "le_cert.pem"), filepath.Join(m.dir, "le_key.pem")); err == nil && time.Now().Before(leaf.NotAfter) {
		m.leCert = cert
		m.leLeaf = leaf
	}
	if cert, leaf, err := loadKeyPair(filepath.Join(m.dir, "self_cert.pem"), filepath.Join(m.dir, "self_key.pem")); err == nil && time.Now().Before(leaf.NotAfter) {
		m.selfCert = cert
		m.selfLeaf = leaf
	}
}

func loadKeyPair(certPath, keyPath string) (*tls.Certificate, *x509.Certificate, error) {
	c, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, nil, err
	}
	if len(c.Certificate) == 0 {
		return nil, nil, fmt.Errorf("empty certificate chain")
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	c.Leaf = leaf
	return &c, leaf, nil
}

// NormalizeDuckSubdomain validates a DuckDNS label (with or without .duckdns.org).
func NormalizeDuckSubdomain(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", nil
	}
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".duckdns.org")
	if idx := strings.IndexByte(s, ':'); idx > 0 {
		s = s[:idx]
	}
	if !duckSubRE.MatchString(s) {
		return "", fmt.Errorf("invalid DuckDNS subdomain %q (use letters, numbers, and hyphens only)", raw)
	}
	return s, nil
}

// Configure updates live HTTPS state and domain without restarting the server.
func (m *Manager) Configure(enabled bool, duckSubdomain string) error {
	sub, err := NormalizeDuckSubdomain(duckSubdomain)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.enabled = enabled
	if sub != "" {
		m.domain = sub + ".duckdns.org"
	} else {
		m.domain = ""
	}
	needSelf := enabled && (m.selfCert == nil || m.selfLeaf == nil || time.Until(m.selfLeaf.NotAfter) < 7*24*time.Hour || !selfCertCoversLAN(m.selfLeaf))
	m.mu.Unlock()

	if needSelf {
		return m.ensureSelfSigned()
	}
	return nil
}

// Enabled reports whether HTTPS redirection and TLS handling are active.
func (m *Manager) Enabled() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enabled
}

// ActiveTrustedDomain returns the DuckDNS domain only when a valid Let's Encrypt cert covers it.
func (m *Manager) ActiveTrustedDomain() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.enabled || m.domain == "" || m.leCert == nil || m.leLeaf == nil {
		return ""
	}
	if !time.Now().Before(m.leLeaf.NotAfter) {
		return ""
	}
	if !leafCoversDomain(m.leLeaf, m.domain) {
		return ""
	}
	return m.domain
}

func leafCoversDomain(leaf *x509.Certificate, domain string) bool {
	if leaf == nil || domain == "" {
		return false
	}
	return leaf.VerifyHostname(domain) == nil
}

// Status returns a snapshot of the current TLS status.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{Mode: "off", LANIP: PrimaryLANIPv4()}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := Status{
		Enabled:   m.enabled,
		Mode:      "off",
		Domain:    m.domain,
		LastError: m.lastErr,
		Renewing:  m.renewing,
		LANIP:     PrimaryLANIPv4(),
	}
	if !m.enabled {
		return st
	}
	if m.leCert != nil && m.leLeaf != nil && time.Now().Before(m.leLeaf.NotAfter) && (m.domain == "" || leafCoversDomain(m.leLeaf, m.domain)) {
		st.Mode = "letsencrypt"
		st.ExpiresAt = m.leLeaf.NotAfter.UTC().Format("2006-01-02")
		st.DaysLeft = int(time.Until(m.leLeaf.NotAfter).Hours() / 24)
		return st
	}
	st.Mode = "self-signed"
	if m.selfLeaf != nil {
		st.ExpiresAt = m.selfLeaf.NotAfter.UTC().Format("2006-01-02")
		st.DaysLeft = int(time.Until(m.selfLeaf.NotAfter).Hours() / 24)
	}
	return st
}

// GetCertificate selects the Let's Encrypt cert for the DuckDNS domain and self-signed fallback for raw IPs/localhost.
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	m.mu.RLock()
	leCert, leLeaf, domain := m.leCert, m.leLeaf, m.domain
	selfCert, selfLeaf := m.selfCert, m.selfLeaf
	m.mu.RUnlock()

	now := time.Now()
	leValid := leCert != nil && leLeaf != nil && now.Before(leLeaf.NotAfter) && (domain == "" || leafCoversDomain(leLeaf, domain))
	sni := ""
	if hello != nil {
		sni = strings.TrimSpace(hello.ServerName)
	}

	if leValid && (sni == "" || (domain != "" && strings.EqualFold(sni, domain))) {
		return leCert, nil
	}
	if selfCert != nil && selfLeaf != nil && now.Before(selfLeaf.NotAfter) {
		return selfCert, nil
	}
	if leValid {
		return leCert, nil
	}
	if err := m.ensureSelfSigned(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.selfCert == nil {
		return nil, fmt.Errorf("no TLS certificate available")
	}
	return m.selfCert, nil
}

// PrimaryLANIPv4 returns the host's preferred outbound IPv4 address.
func PrimaryLANIPv4() string {
	conn, err := net.DialTimeout("udp", "1.1.1.1:80", 300*time.Millisecond)
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			if ip4 := addr.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
				return ip4.String()
			}
		}
	}
	for _, ip := range localIPv4s() {
		return ip.String()
	}
	return ""
}

func localIPv4s() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
				out = append(out, ip4)
			}
		}
	}
	return out
}

func selfCertCoversLAN(leaf *x509.Certificate) bool {
	if leaf == nil {
		return false
	}
	lan := localIPv4s()
	if len(lan) == 0 {
		return true
	}
	have := make(map[string]bool, len(leaf.IPAddresses))
	for _, ip := range leaf.IPAddresses {
		have[ip.String()] = true
	}
	for _, ip := range lan {
		if !have[ip.String()] {
			return false
		}
	}
	return true
}

func (m *Manager) ensureSelfSigned() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return err
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	ips = append(ips, localIPv4s()...)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Ark Offline Command Center"},
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(825 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	tlsCert.Leaf = leaf

	if m.dir != "" {
		_ = writeFileAtomic(filepath.Join(m.dir, "self_cert.pem"), certPEM, 0o644)
		_ = writeFileAtomic(filepath.Join(m.dir, "self_key.pem"), keyPEM, 0o600)
	}
	m.mu.Lock()
	m.selfCert = &tlsCert
	m.selfLeaf = leaf
	m.mu.Unlock()
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
