package tlsutil

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func b64url(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func (m *Manager) setLastError(msg string) {
	m.mu.Lock()
	m.lastErr = msg
	m.mu.Unlock()
}

// UpdateDuckDNSIP updates the DuckDNS A record to lanIP.
func (m *Manager) UpdateDuckDNSIP(ctx context.Context, subdomain, token, lanIP string) error {
	sub, err := NormalizeDuckSubdomain(subdomain)
	if err != nil || sub == "" {
		return fmt.Errorf("valid DuckDNS subdomain required")
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return fmt.Errorf("DuckDNS token required")
	}
	u := fmt.Sprintf("%s?domains=%s&token=%s&ip=%s", m.duckBaseURL, url.QueryEscape(sub), url.QueryEscape(tok), url.QueryEscape(strings.TrimSpace(lanIP)))
	return doDuckCall(ctx, u, "update IP")
}

// SetDuckDNSTXT sets or clears the _acme-challenge TXT record on DuckDNS.
func (m *Manager) SetDuckDNSTXT(ctx context.Context, subdomain, token, txt string, clear bool) error {
	sub, err := NormalizeDuckSubdomain(subdomain)
	if err != nil || sub == "" {
		return fmt.Errorf("valid DuckDNS subdomain required")
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return fmt.Errorf("DuckDNS token required")
	}
	q := fmt.Sprintf("%s?domains=%s&token=%s&txt=%s", m.duckBaseURL, url.QueryEscape(sub), url.QueryEscape(tok), url.QueryEscape(txt))
	if clear {
		q += "&clear=true"
	}
	return doDuckCall(ctx, q, "update TXT")
}

func doDuckCall(ctx context.Context, rawURL, action string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	cli := &http.Client{Timeout: 15 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("DuckDNS %s request failed: %w", action, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	txt := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(txt, "OK") {
		return fmt.Errorf("DuckDNS %s failed (HTTP %d: %s) — check subdomain and token", action, resp.StatusCode, txt)
	}
	return nil
}

// NeedsRenewal reports whether the Let's Encrypt cert is missing, mismatched, or expires within 30 days.
func (m *Manager) NeedsRenewal() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.enabled || m.domain == "" {
		return false
	}
	if m.leCert == nil || m.leLeaf == nil {
		return true
	}
	if !leafCoversDomain(m.leLeaf, m.domain) {
		return true
	}
	return time.Until(m.leLeaf.NotAfter) < 30*24*time.Hour
}

// StartAutoRenew keeps the DuckDNS LAN IP fresh and renews Let's Encrypt certs when <30 days remain.
func (m *Manager) StartAutoRenew(ctx context.Context, cfgFn func() (enabled bool, sub, token string, online bool)) {
	go func() {
		check := func() {
			enabled, sub, token, online := cfgFn()
			if !enabled || !online || strings.TrimSpace(sub) == "" || strings.TrimSpace(token) == "" {
				return
			}
			_ = m.Configure(true, sub)
			if ip := PrimaryLANIPv4(); ip != "" {
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				if err := m.UpdateDuckDNSIP(cctx, sub, token, ip); err != nil {
					log.Printf("[Ark TLS] DuckDNS IP refresh skipped: %v", err)
				}
				cancel()
			}
			if m.NeedsRenewal() {
				rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				if err := m.ObtainDuckDNSCert(rctx, sub, token); err != nil {
					log.Printf("[Ark TLS] Auto-renewal failed: %v", err)
				} else {
					log.Printf("[Ark TLS] Let's Encrypt certificate renewed for %s.duckdns.org", sub)
				}
				cancel()
			}
		}
		select {
		case <-time.After(20 * time.Second):
			check()
		case <-ctx.Done():
			return
		}
		ticker := time.NewTicker(12 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				check()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// ObtainDuckDNSCert updates DuckDNS A/TXT records, runs ACME v2 DNS-01, saves le_cert.pem/le_key.pem, and hot-swaps TLS.
func (m *Manager) ObtainDuckDNSCert(ctx context.Context, subdomain, token string) error {
	sub, err := NormalizeDuckSubdomain(subdomain)
	if err != nil {
		m.setLastError(err.Error())
		return err
	}
	if sub == "" {
		err := fmt.Errorf("enter a DuckDNS subdomain first")
		m.setLastError(err.Error())
		return err
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		err := fmt.Errorf("enter your DuckDNS token first")
		m.setLastError(err.Error())
		return err
	}
	domain := sub + ".duckdns.org"

	m.mu.Lock()
	if m.renewing {
		m.mu.Unlock()
		return fmt.Errorf("certificate request already in progress")
	}
	m.renewing = true
	m.lastErr = ""
	m.domain = domain
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.renewing = false
		m.mu.Unlock()
	}()

	fail := func(err error) error {
		m.setLastError(err.Error())
		return err
	}

	if lanIP := PrimaryLANIPv4(); lanIP != "" {
		if err := m.UpdateDuckDNSIP(ctx, sub, tok, lanIP); err != nil {
			return fail(err)
		}
	}

	acctKey, err := m.loadOrCreateAccountKey()
	if err != nil {
		return fail(fmt.Errorf("ACME account key error: %w", err))
	}

	client := newACMEClient(m.acmeDirURL, acctKey)
	if err := client.fetchDirectory(ctx); err != nil {
		return fail(fmt.Errorf("could not reach Let's Encrypt (are you online?): %w", err))
	}
	if err := client.ensureAccount(ctx); err != nil {
		return fail(fmt.Errorf("ACME account registration failed: %w", err))
	}

	order, orderURL, err := client.newOrder(ctx, domain)
	if err != nil {
		return fail(fmt.Errorf("ACME order failed: %w", err))
	}
	if len(order.Authorizations) == 0 {
		return fail(fmt.Errorf("ACME order returned no authorizations"))
	}

	authz, err := client.fetchAuthz(ctx, order.Authorizations[0])
	if err != nil {
		return fail(err)
	}
	var dnsCh *acmeChallenge
	for i := range authz.Challenges {
		if authz.Challenges[i].Type == "dns-01" {
			dnsCh = &authz.Challenges[i]
			break
		}
	}
	if dnsCh == nil {
		return fail(fmt.Errorf("ACME server did not offer dns-01 challenge"))
	}

	if authz.Status != "valid" {
		txt := dns01TXTValue(dnsCh.Token, acctKey)
		if err := m.SetDuckDNSTXT(ctx, sub, tok, txt, false); err != nil {
			return fail(err)
		}
		defer func() {
			clearCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = m.SetDuckDNSTXT(clearCtx, sub, tok, "", true)
			cancel()
		}()

		if !m.skipDNSWait {
			waitForTXTRecord(ctx, "_acme-challenge."+domain, txt, 35*time.Second)
		}
		if err := client.triggerChallenge(ctx, dnsCh.URL); err != nil {
			return fail(fmt.Errorf("challenge trigger failed: %w", err))
		}
		if err := client.pollStatus(ctx, order.Authorizations[0], "valid", 70*time.Second); err != nil {
			return fail(fmt.Errorf("DNS-01 verification failed: %w", err))
		}
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fail(err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: domain},
		DNSNames: []string{domain},
	}, leafKey)
	if err != nil {
		return fail(err)
	}

	order, err = client.finalizeOrder(ctx, order.Finalize, csrDER)
	if err != nil {
		return fail(fmt.Errorf("ACME finalize failed: %w", err))
	}
	if order.Status != "valid" {
		if err := client.pollStatus(ctx, orderURL, "valid", 45*time.Second); err != nil {
			return fail(fmt.Errorf("ACME order did not validate: %w", err))
		}
		order, err = client.fetchOrder(ctx, orderURL)
		if err != nil {
			return fail(err)
		}
	}
	if order.Certificate == "" {
		return fail(fmt.Errorf("ACME order missing certificate URL"))
	}

	certPEM, err := client.downloadCert(ctx, order.Certificate)
	if err != nil {
		return fail(fmt.Errorf("certificate download failed: %w", err))
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return fail(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fail(fmt.Errorf("invalid issued certificate: %w", err))
	}
	leaf, err := x509.ParseCertificate(tlsCert.Certificate[0])
	if err != nil {
		return fail(err)
	}
	tlsCert.Leaf = leaf

	if m.dir != "" {
		if err := writeFileAtomic(filepath.Join(m.dir, "le_cert.pem"), certPEM, 0o644); err != nil {
			return fail(err)
		}
		if err := writeFileAtomic(filepath.Join(m.dir, "le_key.pem"), keyPEM, 0o600); err != nil {
			return fail(err)
		}
	}
	m.mu.Lock()
	m.leCert = &tlsCert
	m.leLeaf = leaf
	m.lastErr = ""
	m.mu.Unlock()
	return nil
}

func (m *Manager) loadOrCreateAccountKey() (*ecdsa.PrivateKey, error) {
	if m.dir != "" {
		p := filepath.Join(m.dir, "le_account.pem")
		if raw, err := os.ReadFile(p); err == nil {
			if blk, _ := pem.Decode(raw); blk != nil {
				if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
					return k, nil
				}
			}
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	if m.dir != "" {
		der, err := x509.MarshalECPrivateKey(k)
		if err == nil {
			_ = writeFileAtomic(filepath.Join(m.dir, "le_account.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
		}
	}
	return k, nil
}

func waitForTXTRecord(ctx context.Context, fqdn, want string, maxWait time.Duration) {
	deadline := time.Now().Add(maxWait)
	minWait := time.Now().Add(5 * time.Second)
	for {
		if ctx.Err() != nil || time.Now().After(deadline) {
			return
		}
		txts, err := net.DefaultResolver.LookupTXT(ctx, fqdn)
		if err == nil {
			for _, t := range txts {
				if strings.TrimSpace(t) == want && time.Now().After(minWait) {
					return
				}
			}
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func ecJWK(pub *ecdsa.PublicKey) map[string]string {
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	pub.X.FillBytes(xBytes)
	pub.Y.FillBytes(yBytes)
	return map[string]string{
		"crv": "P-256",
		"kty": "EC",
		"x":   b64url(xBytes),
		"y":   b64url(yBytes),
	}
}

func dns01TXTValue(token string, acctKey *ecdsa.PrivateKey) string {
	// RFC 7638 canonical JSON key order: crv, kty, x, y.
	jwk := ecJWK(&acctKey.PublicKey)
	canonical := fmt.Sprintf(`{"crv":"%s","kty":"%s","x":"%s","y":"%s"}`, jwk["crv"], jwk["kty"], jwk["x"], jwk["y"])
	thumb := sha256.Sum256([]byte(canonical))
	keyAuth := token + "." + b64url(thumb[:])
	sum := sha256.Sum256([]byte(keyAuth))
	return b64url(sum[:])
}

type acmeDirectory struct {
	NewNonce   string `json:"newNonce"`
	NewAccount string `json:"newAccount"`
	NewOrder   string `json:"newOrder"`
}

type acmeOrder struct {
	Status         string   `json:"status"`
	Authorizations []string `json:"authorizations"`
	Finalize       string   `json:"finalize"`
	Certificate    string   `json:"certificate"`
}

type acmeChallenge struct {
	Type   string `json:"type"`
	URL    string `json:"url"`
	Token  string `json:"token"`
	Status string `json:"status"`
}

type acmeAuthz struct {
	Status     string          `json:"status"`
	Challenges []acmeChallenge `json:"challenges"`
}

type acmeClient struct {
	dirURL string
	key    *ecdsa.PrivateKey
	http   *http.Client
	dir    acmeDirectory
	kid    string
	nonce  string
}

func newACMEClient(dirURL string, key *ecdsa.PrivateKey) *acmeClient {
	return &acmeClient{
		dirURL: dirURL,
		key:    key,
		http:   &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *acmeClient) fetchDirectory(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dirURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ACME directory HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(&c.dir)
}

func (c *acmeClient) getNonce(ctx context.Context) error {
	if c.nonce != "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.dir.NewNonce, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	c.nonce = resp.Header.Get("Replay-Nonce")
	if c.nonce == "" {
		return fmt.Errorf("ACME server did not return Replay-Nonce")
	}
	return nil
}

func (c *acmeClient) jwsPost(ctx context.Context, targetURL string, payload any) (*http.Response, []byte, error) {
	var payloadB64 string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, err
		}
		payloadB64 = b64url(raw)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.getNonce(ctx); err != nil {
			return nil, nil, err
		}
		prot := map[string]any{
			"alg":   "ES256",
			"nonce": c.nonce,
			"url":   targetURL,
		}
		if c.kid != "" {
			prot["kid"] = c.kid
		} else {
			prot["jwk"] = ecJWK(&c.key.PublicKey)
		}
		protRaw, err := json.Marshal(prot)
		if err != nil {
			return nil, nil, err
		}
		protB64 := b64url(protRaw)
		signingInput := protB64 + "." + payloadB64
		digest := sha256.Sum256([]byte(signingInput))
		r, s, err := ecdsa.Sign(rand.Reader, c.key, digest[:])
		if err != nil {
			return nil, nil, err
		}
		sig := make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])

		env, _ := json.Marshal(map[string]string{
			"protected": protB64,
			"payload":   payloadB64,
			"signature": b64url(sig),
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(env))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Content-Type", "application/jose+json")
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		c.nonce = resp.Header.Get("Replay-Nonce")
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(body), "badNonce") && attempt == 0 {
			continue
		}
		return resp, body, nil
	}
	return nil, nil, fmt.Errorf("ACME request failed after nonce retry")
}

func (c *acmeClient) ensureAccount(ctx context.Context) error {
	resp, body, err := c.jwsPost(ctx, c.dir.NewAccount, map[string]any{"termsOfServiceAgreed": true})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	c.kid = resp.Header.Get("Location")
	if c.kid == "" {
		return fmt.Errorf("missing account Location header")
	}
	return nil
}

func (c *acmeClient) newOrder(ctx context.Context, domain string) (acmeOrder, string, error) {
	var o acmeOrder
	resp, body, err := c.jwsPost(ctx, c.dir.NewOrder, map[string]any{
		"identifiers": []map[string]string{{"type": "dns", "value": domain}},
	})
	if err != nil {
		return o, "", err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return o, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &o); err != nil {
		return o, "", err
	}
	return o, resp.Header.Get("Location"), nil
}

func (c *acmeClient) fetchAuthz(ctx context.Context, authzURL string) (acmeAuthz, error) {
	var a acmeAuthz
	resp, body, err := c.jwsPost(ctx, authzURL, nil)
	if err != nil {
		return a, err
	}
	if resp.StatusCode != http.StatusOK {
		return a, fmt.Errorf("fetch authz HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	err = json.Unmarshal(body, &a)
	return a, err
}

func (c *acmeClient) fetchOrder(ctx context.Context, orderURL string) (acmeOrder, error) {
	var o acmeOrder
	resp, body, err := c.jwsPost(ctx, orderURL, nil)
	if err != nil {
		return o, err
	}
	if resp.StatusCode != http.StatusOK {
		return o, fmt.Errorf("fetch order HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	err = json.Unmarshal(body, &o)
	return o, err
}

func (c *acmeClient) triggerChallenge(ctx context.Context, chURL string) error {
	resp, body, err := c.jwsPost(ctx, chURL, map[string]any{})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *acmeClient) pollStatus(ctx context.Context, targetURL, want string, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		resp, body, err := c.jwsPost(ctx, targetURL, nil)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("poll HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var st struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal(body, &st)
		if st.Status == want {
			return nil
		}
		if st.Status == "invalid" {
			return fmt.Errorf("status became invalid: %s", strings.TrimSpace(string(body)))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for status %q (last: %q)", want, st.Status)
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *acmeClient) finalizeOrder(ctx context.Context, finalizeURL string, csrDER []byte) (acmeOrder, error) {
	var o acmeOrder
	resp, body, err := c.jwsPost(ctx, finalizeURL, map[string]string{"csr": b64url(csrDER)})
	if err != nil {
		return o, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return o, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	err = json.Unmarshal(body, &o)
	return o, err
}

func (c *acmeClient) downloadCert(ctx context.Context, certURL string) ([]byte, error) {
	resp, body, err := c.jwsPost(ctx, certURL, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}
