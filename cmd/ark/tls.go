package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ensureSelfSignedTLSCert creates (or reuses) a 10-year local Root CA (ark.crt)
// and signs a <=397-day server leaf certificate (ark-server.crt) covering localhost,
// the machine hostname, and all local IPv4 addresses. This satisfies iOS/macOS/Chrome
// 398-day leaf limits and allows devices to trust ark.crt cleanly as a Root CA.
func ensureSelfSignedTLSCert(dataDir string) (certPath, keyPath string, err error) {
	tlsDir := filepath.Join(dataDir, "tls")
	caCertPath := filepath.Join(tlsDir, "ark.crt")
	caKeyPath := filepath.Join(tlsDir, "ark-ca.key")
	certPath = filepath.Join(tlsDir, "ark-server.crt")
	keyPath = filepath.Join(tlsDir, "ark-server.key")

	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		return "", "", err
	}

	caCert, caKey, caDER, err := ensureLocalRootCA(caCertPath, caKeyPath)
	if err != nil {
		return "", "", err
	}

	wantDNS, wantIPs := currentHostSANs()
	if leafValidForHost(certPath, keyPath, caCert, wantDNS, wantIPs) {
		return certPath, keyPath, nil
	}

	leafPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	leafTmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"Ark Local Archive"},
			CommonName:   "Ark Local Server",
		},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(396 * 24 * time.Hour), // <= 397 days for Apple/Chrome trust
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              wantDNS,
		IPAddresses:           wantIPs,
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, &leafTmpl, caCert, &leafPriv.PublicKey, caKey)
	if err != nil {
		return "", "", err
	}

	// Write full chain (leaf + CA) so clients can verify up to their installed ark.crt root
	certOut, err := os.OpenFile(certPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", "", err
	}
	_ = pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	_ = pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	_ = certOut.Close()

	keyBytes, err := x509.MarshalECPrivateKey(leafPriv)
	if err != nil {
		return "", "", err
	}
	keyOut, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", "", err
	}
	_ = pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	_ = keyOut.Close()

	return certPath, keyPath, nil
}

func ensureLocalRootCA(caCertPath, caKeyPath string) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	if certPEM, err1 := os.ReadFile(caCertPath); err1 == nil {
		if keyPEM, err2 := os.ReadFile(caKeyPath); err2 == nil {
			cb, _ := pem.Decode(certPEM)
			kb, _ := pem.Decode(keyPEM)
			if cb != nil && kb != nil {
				if cert, err3 := x509.ParseCertificate(cb.Bytes); err3 == nil && cert.IsCA && time.Now().Add(30*24*time.Hour).Before(cert.NotAfter) {
					if key, err4 := x509.ParseECPrivateKey(kb.Bytes); err4 == nil {
						return cert, key, cb.Bytes, nil
					}
				}
			}
		}
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	caTmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			Organization: []string{"Ark Local Archive"},
			CommonName:   "Ark Local Root CA",
		},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, &caTmpl, &caTmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, nil, err
	}
	certOut, err := os.OpenFile(caCertPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	_ = certOut.Close()

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, nil, nil, err
	}
	keyOut, err := os.OpenFile(caKeyPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	_ = keyOut.Close()

	parsed, err := x509.ParseCertificate(caDER)
	return parsed, priv, caDER, err
}

func currentHostSANs() ([]string, []net.IP) {
	dns := []string{"localhost"}
	if hn, err := os.Hostname(); err == nil && isASCIIDNSName(hn) && !strings.EqualFold(hn, "localhost") {
		dns = append(dns, hn)
		if !strings.Contains(hn, ".") {
			dns = append(dns, hn+".local")
		}
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP != nil {
				if ip4 := ipNet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					ips = append(ips, ip4)
				}
			}
		}
	}
	return dns, ips
}

func leafValidForHost(certPath, keyPath string, caCert *x509.Certificate, wantDNS []string, wantIPs []net.IP) bool {
	if _, err := os.Stat(keyPath); err != nil {
		return false
	}
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		return false
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil || leaf.IsCA || time.Now().Add(30*24*time.Hour).After(leaf.NotAfter) {
		return false
	}
	if err := leaf.CheckSignatureFrom(caCert); err != nil {
		return false
	}
	for _, ip := range wantIPs {
		found := false
		for _, have := range leaf.IPAddresses {
			if have.Equal(ip) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, d := range wantDNS {
		found := false
		for _, have := range leaf.DNSNames {
			if strings.EqualFold(have, d) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func isASCIIDNSName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 128 || c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// tlsRedirectListener peeks the first byte of incoming TCP connections on an HTTPS port.
// TLS ClientHello (0x16) proceeds to ServeTLS; plain HTTP requests receive a 307 redirect to https://.
type tlsRedirectListener struct {
	net.Listener
}

func newTLSRedirectListener(ln net.Listener) net.Listener {
	return &tlsRedirectListener{Listener: ln}
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (l *tlsRedirectListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		br := bufio.NewReader(conn)
		b, perr := br.Peek(1)
		_ = conn.SetReadDeadline(time.Time{})
		if perr != nil {
			_ = conn.Close()
			continue
		}
		if b[0] == 0x16 {
			return &peekedConn{Conn: conn, r: br}, nil
		}
		// Plain HTTP on HTTPS port: redirect cleanly to https:// in a goroutine and keep accepting
		go handlePlainHTTPRedirect(conn, br)
	}
}

func handlePlainHTTPRedirect(conn net.Conn, br *bufio.Reader) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	reqLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	parts := strings.Fields(reqLine)
	reqPath := "/"
	if len(parts) >= 2 && strings.HasPrefix(parts[1], "/") {
		reqPath = parts[1]
	}
	host := ""
	for i := 0; i < 32; i++ {
		line, err := br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) == "" {
			break
		}
		if len(line) > 5 && strings.EqualFold(line[:5], "host:") {
			host = strings.TrimSpace(line[5:])
			break
		}
	}
	if host == "" {
		host = "localhost"
	}
	loc := "https://" + host + reqPath
	resp := fmt.Sprintf("HTTP/1.1 307 Temporary Redirect\r\nLocation: %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", loc)
	_, _ = conn.Write([]byte(resp))
}
