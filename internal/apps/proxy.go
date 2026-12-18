package apps

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AppRoute holds the reverse proxy and target configuration for a running app module.
type AppRoute struct {
	AppID       string
	Target      *url.URL
	StripPrefix bool
	Proxy       *httputil.ReverseProxy
}

// ProxyManager manages reverse proxies for all running app modules mounted under /a/<id>/.
type ProxyManager struct {
	mu     sync.RWMutex
	routes map[string]*AppRoute
}

// NewProxyManager creates a new ProxyManager.
func NewProxyManager() *ProxyManager {
	return &ProxyManager{
		routes: make(map[string]*AppRoute),
	}
}

// Register registers or updates a reverse proxy target for an app ID.
// If stripPrefix is true, /a/<id> is stripped from the URL path before proxying.
// For apps like kiwix configured with --urlRootLocation /a/<id>, stripPrefix should be false.
func (pm *ProxyManager) Register(appID string, targetURL *url.URL, stripPrefix bool) *httputil.ReverseProxy {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	director := func(req *http.Request) {
		req.URL.Scheme = targetURL.Scheme
		req.URL.Host = targetURL.Host

		if stripPrefix {
			prefix := "/a/" + appID
			if strings.HasPrefix(req.URL.Path, prefix) {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
				if !strings.HasPrefix(req.URL.Path, "/") {
					req.URL.Path = "/" + req.URL.Path
				}
			}
		}

		// Forwarding headers
		if req.TLS != nil {
			req.Header.Set("X-Forwarded-Proto", "https")
		} else {
			req.Header.Set("X-Forwarded-Proto", "http")
		}
		req.Header.Set("X-Forwarded-Host", req.Host)
		req.Header.Set("X-Forwarded-Prefix", "/a/"+appID)

		// Request uncompressed HTML so the proxy can cleanly inject the shared Ark navigation bar.
		if _, ok := req.Header["User-Agent"]; !ok {
			req.Header.Set("User-Agent", "Ark-Proxy")
		}
		req.Header.Del("Accept-Encoding")
	}

	errorHandler := func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
	}

	proxy := &httputil.ReverseProxy{
		Director:       director,
		FlushInterval:  100 * time.Millisecond,
		ErrorHandler:   errorHandler,
		ModifyResponse: injectArkAppNavbar(appID),
	}

	pm.routes[appID] = &AppRoute{
		AppID:       appID,
		Target:      targetURL,
		StripPrefix: stripPrefix,
		Proxy:       proxy,
	}

	return proxy
}

// Unregister removes the reverse proxy route for an app.
func (pm *ProxyManager) Unregister(appID string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	delete(pm.routes, appID)
}

// GetRoute returns the AppRoute for an app ID, if registered.
func (pm *ProxyManager) GetRoute(appID string) (*AppRoute, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	route, ok := pm.routes[appID]
	return route, ok
}

// ServeHTTP inspects requests matching /a/<id>/ and delegates to the registered reverse proxy.
func (pm *ProxyManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/a/") {
		http.NotFound(w, r)
		return
	}

	// Extract app ID from /a/<id> or /a/<id>/...
	subPath := strings.TrimPrefix(path, "/a/")
	parts := strings.SplitN(subPath, "/", 2)
	appID := parts[0]

	if appID == "" {
		http.NotFound(w, r)
		return
	}

	// If request is strictly /a/<id> without trailing slash, redirect to /a/<id>/
	if len(parts) == 1 && !strings.HasSuffix(path, "/") {
		http.Redirect(w, r, "/a/"+url.PathEscape(appID)+"/", http.StatusPermanentRedirect)
		return
	}

	pm.mu.RLock()
	route, ok := pm.routes[appID]
	pm.mu.RUnlock()

	if !ok || route == nil || route.Proxy == nil {
		http.NotFound(w, r)
		return
	}

	route.Proxy.ServeHTTP(w, r)
}

func injectArkAppNavbar(appID string) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK || resp.ContentLength > 4*1024*1024 {
			return nil
		}
		ct := resp.Header.Get("Content-Type")
		if !strings.Contains(strings.ToLower(ct), "text/html") || resp.Header.Get("Content-Encoding") != "" {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		resp.Body.Close()
		if err != nil {
			return err
		}

		extraBtn := ""

		navbar := `<style id="ark-proxy-nav-style">html{padding-top:40px!important;scroll-padding-top:40px!important;}#ark-proxy-nav{position:fixed!important;top:0!important;left:0!important;right:0!important;width:100%!important;height:40px!important;margin:0!important;box-sizing:border-box!important;z-index:2147483647!important;}</style>` +
			`<nav id="ark-proxy-nav" style="position:fixed;top:0;left:0;right:0;width:100%;height:40px;margin:0;box-sizing:border-box;z-index:2147483647;background:#1B2E26;border-bottom:1px solid #2A4338;padding:0 16px;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;display:flex;align-items:center;gap:14px;overflow-x:auto;box-shadow:0 2px 6px rgba(27,46,38,.18);line-height:1.3;">` +
			`<a href="/" style="color:#F5F2EB;font-weight:700;text-decoration:none;font-size:15px;white-space:nowrap;flex-shrink:0;">&#8592; Ark Home</a>` +
			`<span style="color:#436153;flex-shrink:0;">|</span>` +
			`<a href="/library" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Library</a>` +
			`<a href="/kiwix" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Kiwix Catalog</a>` +
			`<a href="/get-content" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Get Content</a>` +
			`<a href="/field-guide" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Field Guide</a>` +
			`<a href="/maps" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Maps</a>` +
			`<a href="/ask" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Ask AI</a>` +
			`<a href="/system" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">System</a>` +
			`<a href="/settings" style="color:#C9DAD1;font-weight:500;text-decoration:none;font-size:14px;white-space:nowrap;flex-shrink:0;">Settings</a>` +
			extraBtn + `</nav>`

		replaced := insertAfterBodyOpen(body, []byte(navbar))
		resp.Body = io.NopCloser(bytes.NewReader(replaced))
		resp.ContentLength = int64(len(replaced))
		resp.Header.Set("Content-Length", strconv.Itoa(len(replaced)))
		return nil
	}
}

func insertAfterBodyOpen(htmlBytes, snippet []byte) []byte {
	lower := bytes.ToLower(htmlBytes)
	idx := bytes.Index(lower, []byte("<body"))
	if idx >= 0 {
		end := bytes.IndexByte(lower[idx:], '>')
		if end >= 0 {
			pos := idx + end + 1
			out := make([]byte, 0, len(htmlBytes)+len(snippet))
			out = append(out, htmlBytes[:pos]...)
			out = append(out, snippet...)
			out = append(out, htmlBytes[pos:]...)
			return out
		}
	}
	return bytes.Replace(htmlBytes, []byte("</body>"), append(snippet, []byte("</body>")...), 1)
}
