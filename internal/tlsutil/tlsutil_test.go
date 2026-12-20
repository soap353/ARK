package tlsutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestManagerSelfSignedAndReload(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	if err := m.Configure(true, ""); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	cert, err := m.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil || cert == nil {
		t.Fatalf("GetCertificate: err=%v cert=%v", err, cert)
	}
	if err := cert.Leaf.VerifyHostname("localhost"); err != nil {
		t.Fatalf("expected cert to cover localhost: %v", err)
	}
	if err := cert.Leaf.VerifyHostname("127.0.0.1"); err != nil {
		t.Fatalf("expected cert to cover 127.0.0.1: %v", err)
	}
	st := m.Status()
	if !st.Enabled || st.Mode != "self-signed" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "tls", "self_cert.pem")); err != nil {
		t.Fatalf("expected persisted self_cert.pem: %v", err)
	}
	m2 := NewManager(dir)
	if err := m2.Configure(true, ""); err != nil {
		t.Fatalf("Configure reload: %v", err)
	}
	if m2.selfLeaf == nil || m2.selfLeaf.SerialNumber.Cmp(m.selfLeaf.SerialNumber) != 0 {
		t.Fatalf("expected reload to reuse persisted self-signed cert")
	}
}

func TestMuxListenerSplitsHTTPAndHTTPS(t *testing.T) {
	m := NewManager(t.TempDir())
	_ = m.Configure(false, "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	muxLn := NewMuxListener(ln, m.Enabled)
	defer muxLn.Close()

	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		_, _ = fmt.Fprintf(w, "ok:%s", scheme)
	})

	httpSrv := &http.Server{Handler: WrapHTTPWithRedirect(m, port, nil, app)}
	httpsSrv := &http.Server{Handler: app}
	tlsLn := tls.NewListener(muxLn.TLS(), &tls.Config{GetCertificate: m.GetCertificate, MinVersion: tls.VersionTLS12})

	go httpSrv.Serve(muxLn.HTTP())
	go httpsSrv.Serve(tlsLn)
	defer httpSrv.Close()
	defer httpsSrv.Close()

	cli := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:       5 * time.Second,
	}

	// 1. HTTPS disabled -> plain HTTP serves 200 directly.
	resp, err := cli.Get("http://127.0.0.1:" + port + "/hello")
	if err != nil {
		t.Fatalf("HTTP when disabled: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when HTTPS disabled, got %d", resp.StatusCode)
	}

	// 2. Enable HTTPS live (no restart) -> plain HTTP redirects to https:// on same port.
	if err := m.Configure(true, ""); err != nil {
		t.Fatalf("enable HTTPS: %v", err)
	}
	resp, err = cli.Get("http://127.0.0.1:" + port + "/hello")
	if err != nil {
		t.Fatalf("HTTP when enabled: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "https://127.0.0.1:"+port+"/hello") {
		t.Fatalf("expected 302 to https, got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 3. HTTPS on the exact same port serves 200 over TLS.
	resp, err = cli.Get("https://127.0.0.1:" + port + "/hello")
	if err != nil {
		t.Fatalf("HTTPS request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over HTTPS, got %d", resp.StatusCode)
	}
}

func TestObtainDuckDNSCertMockACME(t *testing.T) {
	var mu sync.Mutex
	var duckCalls []string
	var issuedCertPEM []byte

	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	var mockSrv *httptest.Server
	mockSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/duck":
			duckCalls = append(duckCalls, r.URL.RawQuery)
			_, _ = w.Write([]byte("OK"))
		case "/acme/dir":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"newNonce":   mockSrv.URL + "/acme/nonce",
				"newAccount": mockSrv.URL + "/acme/acct",
				"newOrder":   mockSrv.URL + "/acme/order",
			})
		case "/acme/nonce":
			w.Header().Set("Replay-Nonce", "nonce-123")
			w.WriteHeader(http.StatusNoContent)
		case "/acme/acct":
			w.Header().Set("Replay-Nonce", "nonce-124")
			w.Header().Set("Location", mockSrv.URL+"/acme/acct/1")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "valid"})
		case "/acme/order":
			w.Header().Set("Replay-Nonce", "nonce-125")
			w.Header().Set("Location", mockSrv.URL+"/acme/order/1")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         "pending",
				"authorizations": []string{mockSrv.URL + "/acme/authz/1"},
				"finalize":       mockSrv.URL + "/acme/finalize/1",
			})
		case "/acme/authz/1":
			w.Header().Set("Replay-Nonce", "nonce-126")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "valid",
				"challenges": []map[string]string{{
					"type":   "dns-01",
					"url":    mockSrv.URL + "/acme/ch/1",
					"token":  "tok-abc",
					"status": "pending",
				}},
			})
		case "/acme/ch/1":
			w.Header().Set("Replay-Nonce", "nonce-127")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "valid"})
		case "/acme/finalize/1":
			var env struct {
				Payload string `json:"payload"`
			}
			_ = json.NewDecoder(r.Body).Decode(&env)
			rawPayload, _ := base64.RawURLEncoding.DecodeString(env.Payload)
			var req struct {
				CSR string `json:"csr"`
			}
			_ = json.Unmarshal(rawPayload, &req)
			csrDER, _ := base64.RawURLEncoding.DecodeString(req.CSR)
			csr, err := x509.ParseCertificateRequest(csrDER)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			tmpl := &x509.Certificate{
				SerialNumber: big.NewInt(42),
				Subject:      pkix.Name{CommonName: csr.Subject.CommonName},
				DNSNames:     csr.DNSNames,
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(90 * 24 * time.Hour),
			}
			der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, csr.PublicKey, caKey)
			issuedCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
			w.Header().Set("Replay-Nonce", "nonce-128")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":      "valid",
				"certificate": mockSrv.URL + "/acme/cert/1",
			})
		case "/acme/cert/1":
			w.Header().Set("Replay-Nonce", "nonce-129")
			w.Header().Set("Content-Type", "application/pem-certificate-chain")
			_, _ = w.Write(issuedCertPEM)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockSrv.Close()

	dir := t.TempDir()
	m := NewManager(dir)
	m.acmeDirURL = mockSrv.URL + "/acme/dir"
	m.duckBaseURL = mockSrv.URL + "/duck"
	m.skipDNSWait = true
	if err := m.Configure(true, "MyArk.duckdns.org"); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if err := m.ObtainDuckDNSCert(context.Background(), "myark", "secret-token"); err != nil {
		t.Fatalf("ObtainDuckDNSCert: %v", err)
	}
	if got := m.ActiveTrustedDomain(); got != "myark.duckdns.org" {
		t.Fatalf("expected active trusted domain myark.duckdns.org, got %q", got)
	}
	if st := m.Status(); st.Mode != "letsencrypt" || st.DaysLeft < 88 {
		t.Fatalf("unexpected status after issuance: %+v", st)
	}
	if len(duckCalls) == 0 || !strings.Contains(duckCalls[0], "domains=myark") {
		t.Fatalf("expected DuckDNS IP update call, got %v", duckCalls)
	}
	if _, err := os.Stat(filepath.Join(dir, "tls", "le_cert.pem")); err != nil {
		t.Fatalf("expected saved le_cert.pem: %v", err)
	}
}
