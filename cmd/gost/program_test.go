package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-gost/core/logger"
	"github.com/go-gost/x/config"
	"github.com/go-gost/x/config/parsing"
	xlogger "github.com/go-gost/x/logger"
	xmetrics "github.com/go-gost/x/metrics"
	"github.com/go-gost/x/registry"
)

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral tcp: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startTestBackend(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "backend-ok")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startTestProgram(t *testing.T, cfgContent string) (*program, string) {
	t.Helper()
	return startTestProgramWithReload(t, cfgContent, 0)
}

func startTestProgramWithReload(t *testing.T, cfgContent string, reloadPeriod time.Duration) (*program, string) {
	t.Helper()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "gost.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	origCfgFiles := cfgFiles
	origServices := services
	origNodes := nodes
	origDebug := debug
	origTrace := trace
	origApiAddr := apiAddr
	origMetricsAddr := metricsAddr
	origOutputFormat := outputFormat
	origReload := reload
	origGlobalCfg := config.Global()
	origTLS := parsing.DefaultTLSConfig()
	origMetricsEnabled := xmetrics.IsEnabled()
	origLogger := logger.Default()

	cfgFiles = stringList{cfgPath}
	services = nil
	nodes = nil
	debug = false
	trace = false
	apiAddr = ""
	metricsAddr = ""
	outputFormat = ""
	reload = reloadPeriod
	xmetrics.Enable(false)
	logger.SetDefault(xlogger.NewLogger(xlogger.OutputOption(io.Discard)))

	p := &program{}
	if err := p.Init(nil); err != nil {
		t.Fatalf("program.Init: %v", err)
	}
	if err := p.Start(); err != nil {
		t.Fatalf("program.Start: %v", err)
	}

	t.Cleanup(func() {
		_ = p.Stop()
		for name := range registry.ServiceRegistry().GetAll() {
			registry.ServiceRegistry().Unregister(name)
		}
		cfgFiles = origCfgFiles
		services = origServices
		nodes = origNodes
		debug = origDebug
		trace = origTrace
		apiAddr = origApiAddr
		metricsAddr = origMetricsAddr
		outputFormat = origOutputFormat
		reload = origReload
		config.Set(origGlobalCfg)
		if origTLS != nil {
			parsing.SetDefaultTLSConfig(origTLS)
		}
		xmetrics.Enable(origMetricsEnabled)
		if origLogger != nil {
			logger.SetDefault(origLogger)
		}
	})

	return p, cfgPath
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := fn(); err == nil {
			return
		} else {
			lastErr = err
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", desc, lastErr)
}

func proxyHTTPGet(proxyAddr, username, password, targetURL string) (int, string, error) {
	proxyURL := &url.URL{
		Scheme: "http",
		Host:   proxyAddr,
	}
	if username != "" || password != "" {
		proxyURL.User = url.UserPassword(username, password)
	}

	tr := &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		DisableKeepAlives: true,
		DialContext: (&net.Dialer{
			Timeout: 500 * time.Millisecond,
		}).DialContext,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   1500 * time.Millisecond,
	}
	resp, err := client.Get(targetURL)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(body), nil
}

func fetchConfigAPI(apiAddr string) (string, *config.Config, error) {
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: (&net.Dialer{
			Timeout: 500 * time.Millisecond,
		}).DialContext,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   1500 * time.Millisecond,
	}
	resp, err := client.Get("http://" + apiAddr + "/config")
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return string(body), nil, fmt.Errorf("GET /config status %d: %s", resp.StatusCode, string(body))
	}
	var cfg config.Config
	if err := json.Unmarshal(body, &cfg); err != nil {
		return string(body), nil, fmt.Errorf("unmarshal /config: %w", err)
	}
	return string(body), &cfg, nil
}

func assertNotListening(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatalf("expected %s to refuse connections (no zombie listener), but TCP connect succeeded", addr)
	}
}

func assertProxyOK(t *testing.T, proxyAddr, user, pass, targetURL string) {
	t.Helper()
	waitUntil(t, 3*time.Second, fmt.Sprintf("proxy %s to serve 200 OK", proxyAddr), func() error {
		code, body, err := proxyHTTPGet(proxyAddr, user, pass, targetURL)
		if err != nil {
			return err
		}
		if code != http.StatusOK || body != "backend-ok" {
			return fmt.Errorf("got status=%d body=%q, want 200 backend-ok", code, body)
		}
		return nil
	})
}

func assertProxyAuthRejected(t *testing.T, proxyAddr, user, pass, targetURL string) {
	t.Helper()
	code, _, err := proxyHTTPGet(proxyAddr, user, pass, targetURL)
	if err != nil {
		t.Fatalf("proxy request with wrong auth failed unexpectedly: %v", err)
	}
	if code != http.StatusProxyAuthRequired {
		t.Fatalf("proxy status with wrong auth = %d, want %d", code, http.StatusProxyAuthRequired)
	}
}

func TestReloadConfigRollbackOnLoadFailure(t *testing.T) {
	cases := []struct {
		name       string
		brokenSpec func(svc0Addr, svc1Addr, badAddr string) string
		wantAbsent string
	}{
		{
			name: "unknown_handler",
			brokenSpec: func(svc0Addr, svc1Addr, badAddr string) string {
				return fmt.Sprintf(`
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
  - name: svc_bad
    addr: %s
    handler:
      type: nonexistent
    listener:
      type: tcp
`, svc0Addr, svc1Addr, badAddr)
			},
			wantAbsent: "nonexistent",
		},
		{
			name: "invalid_port",
			brokenSpec: func(svc0Addr, svc1Addr, _ string) string {
				return fmt.Sprintf(`
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
  - name: svc_bad
    addr: 127.0.0.1:99999
    handler:
      type: http
    listener:
      type: tcp
`, svc0Addr, svc1Addr)
			},
			wantAbsent: "svc_bad",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := startTestBackend(t)
			apiListen := freeTCPAddr(t)
			svc0Addr := freeTCPAddr(t)
			svc1Addr := freeTCPAddr(t)
			badAddr := freeTCPAddr(t)

			initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, apiListen, svc0Addr)

			p, cfgPath := startTestProgram(t, initialYAML)

			// Verify initial state: svc0 works with original auth and GET /config has svc0.
			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)
			waitUntil(t, 2*time.Second, "initial GET /config", func() error {
				_, cfg, err := fetchConfigAPI(apiListen)
				if err != nil {
					return err
				}
				if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
					return fmt.Errorf("unexpected initial services: %+v", cfg.Services)
				}
				return nil
			})

			// Overwrite with broken config that modifies svc0, adds valid svc1, and adds svc_bad.
			brokenYAML := fmt.Sprintf("log:\n  output: none\napi:\n  addr: %s\n", apiListen) + tc.brokenSpec(svc0Addr, svc1Addr, badAddr)
			if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
				t.Fatalf("write broken config: %v", err)
			}

			if err := p.reloadConfig(); err == nil {
				t.Fatalf("expected reloadConfig to return an error for %s, got nil", tc.name)
			}

			// 1. svc0 must STILL serve traffic with original auth and reject the broken config's auth.
			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)

			// 2. svc1 must NOT be left listening as a zombie listener.
			assertNotListening(t, svc1Addr)

			// 3. ServiceRegistry must only contain svc0.
			svcs := registry.ServiceRegistry().GetAll()
			if len(svcs) != 1 || svcs["svc0"] == nil {
				t.Fatalf("ServiceRegistry after rollback = %v, want only svc0", svcs)
			}

			// 4. GET /config must STILL return original config without broken service/handler.
			raw, cfg, err := fetchConfigAPI(apiListen)
			if err != nil {
				t.Fatalf("GET /config after failed reload: %v", err)
			}
			if strings.Contains(raw, tc.wantAbsent) || strings.Contains(raw, "svc1") {
				t.Fatalf("GET /config exposed rejected config:\n%s", raw)
			}
			if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
				t.Fatalf("GET /config services = %+v, want only svc0", cfg.Services)
			}
			if cfg.Services[0].Handler == nil || cfg.Services[0].Handler.Auth == nil ||
				cfg.Services[0].Handler.Auth.Username != "alice" || cfg.Services[0].Handler.Auth.Password != "secret" {
				t.Fatalf("GET /config svc0 auth = %+v, want alice/secret", cfg.Services[0].Handler)
			}
		})
	}
}

func TestReloadConfigRollbackOnPreServiceLoadFailure(t *testing.T) {
	backend := startTestBackend(t)
	apiListen := freeTCPAddr(t)
	svc0Addr := freeTCPAddr(t)

	initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
authers:
  - name: auth0
    auths:
      - username: alice
        password: secret
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auther: auth0
    listener:
      type: tcp
`, apiListen, svc0Addr)

	p, cfgPath := startTestProgram(t, initialYAML)
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)

	// Duplicate auther name fails in loader.Load BEFORE reaching the services loop,
	// after partially updating AutherRegistry with bob:newpass.
	brokenYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
authers:
  - name: auth0
    auths:
      - username: bob
        password: newpass
  - name: auth0
    auths:
      - username: dup
        password: dup
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auther: auth0
    listener:
      type: tcp
`, apiListen, svc0Addr)

	if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
		t.Fatalf("write broken config: %v", err)
	}
	if err := p.reloadConfig(); err == nil {
		t.Fatal("expected reloadConfig to fail on duplicate auther, got nil")
	}

	// Both svc0 and AutherRegistry must be restored to alice:secret.
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)

	raw, _, err := fetchConfigAPI(apiListen)
	if err != nil {
		t.Fatalf("GET /config after failed reload: %v", err)
	}
	if strings.Contains(raw, "newpass") || !strings.Contains(raw, "alice") {
		t.Fatalf("GET /config did not preserve original authers:\n%s", raw)
	}
}

func TestReloadConfigRollbackOnRunFailure(t *testing.T) {
	cases := []struct {
		name           string
		brokenAPIAddr  string
		brokenMetrAddr string
	}{
		{
			name:           "invalid_api_addr",
			brokenAPIAddr:  "127.0.0.1:99999",
			brokenMetrAddr: "", // keep valid metrics addr
		},
		{
			name:           "invalid_metrics_addr",
			brokenAPIAddr:  "", // keep valid api addr
			brokenMetrAddr: "127.0.0.1:99999",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := startTestBackend(t)
			apiListen := freeTCPAddr(t)
			metricsListen := freeTCPAddr(t)
			svc0Addr := freeTCPAddr(t)
			svc1Addr := freeTCPAddr(t)

			initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
metrics:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, apiListen, metricsListen, svc0Addr)

			p, cfgPath := startTestProgram(t, initialYAML)
			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			waitUntil(t, 2*time.Second, "initial API ready", func() error {
				_, _, err := fetchConfigAPI(apiListen)
				return err
			})
			waitUntil(t, 2*time.Second, "initial metrics ready", func() error {
				resp, err := http.Get("http://" + metricsListen + "/metrics")
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("metrics status %d", resp.StatusCode)
				}
				return nil
			})

			newAPI := tc.brokenAPIAddr
			if newAPI == "" {
				newAPI = apiListen
			}
			newMetrics := tc.brokenMetrAddr
			if newMetrics == "" {
				newMetrics = metricsListen
			}

			brokenYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
metrics:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
`, newAPI, newMetrics, svc0Addr, svc1Addr)

			if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
				t.Fatalf("write broken config: %v", err)
			}
			if err := p.reloadConfig(); err == nil {
				t.Fatalf("expected reloadConfig to fail for %s, got nil", tc.name)
			}

			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)
			assertNotListening(t, svc1Addr)

			waitUntil(t, 2*time.Second, "restored API ready", func() error {
				raw, cfg, err := fetchConfigAPI(apiListen)
				if err != nil {
					return err
				}
				if strings.Contains(raw, "svc1") || strings.Contains(raw, "99999") {
					return fmt.Errorf("API returned broken config: %s", raw)
				}
				if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
					return fmt.Errorf("unexpected services: %+v", cfg.Services)
				}
				return nil
			})

			waitUntil(t, 2*time.Second, "restored metrics ready", func() error {
				resp, err := http.Get("http://" + metricsListen + "/metrics")
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("metrics status %d", resp.StatusCode)
				}
				return nil
			})
		})
	}
}

func TestReloadConfigParserErrorPreservesState(t *testing.T) {
	backend := startTestBackend(t)
	apiListen := freeTCPAddr(t)
	svc0Addr := freeTCPAddr(t)

	initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, apiListen, svc0Addr)

	p, cfgPath := startTestProgram(t, initialYAML)
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)

	// Write malformed YAML.
	if err := os.WriteFile(cfgPath, []byte("services:\n  - [unclosed\n\tbad: yaml: :"), 0o600); err != nil {
		t.Fatalf("write malformed yaml: %v", err)
	}

	if err := p.reloadConfig(); err == nil {
		t.Fatal("expected reloadConfig to fail on malformed YAML, got nil")
	}

	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)

	_, cfg, err := fetchConfigAPI(apiListen)
	if err != nil {
		t.Fatalf("GET /config after parse failure: %v", err)
	}
	if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
		t.Fatalf("GET /config services = %+v, want only svc0", cfg.Services)
	}
}

func TestReloadConfigValidReloadSucceeds(t *testing.T) {
	backend := startTestBackend(t)
	apiListen := freeTCPAddr(t)
	svc0Addr := freeTCPAddr(t)
	svc1Addr := freeTCPAddr(t)

	initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, apiListen, svc0Addr)

	p, cfgPath := startTestProgram(t, initialYAML)
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	waitUntil(t, 2*time.Second, "initial API ready", func() error {
		_, _, err := fetchConfigAPI(apiListen)
		return err
	})

	updatedYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
`, apiListen, svc0Addr, svc1Addr)

	if err := os.WriteFile(cfgPath, []byte(updatedYAML), 0o600); err != nil {
		t.Fatalf("write updated config: %v", err)
	}

	if err := p.reloadConfig(); err != nil {
		t.Fatalf("valid reloadConfig failed: %v", err)
	}

	assertProxyOK(t, svc0Addr, "bob", "newpass", backend.URL)
	assertProxyAuthRejected(t, svc0Addr, "alice", "secret", backend.URL)
	assertProxyOK(t, svc1Addr, "", "", backend.URL)

	waitUntil(t, 2*time.Second, "updated GET /config", func() error {
		_, cfg, err := fetchConfigAPI(apiListen)
		if err != nil {
			return err
		}
		if len(cfg.Services) != 2 {
			return fmt.Errorf("got %d services, want 2", len(cfg.Services))
		}
		return nil
	})
}

func TestReloadViaAutoReloadTickerRollback(t *testing.T) {
	backend := startTestBackend(t)
	apiListen := freeTCPAddr(t)
	svc0Addr := freeTCPAddr(t)
	svc1Addr := freeTCPAddr(t)

	initialYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, apiListen, svc0Addr)

	_, cfgPath := startTestProgramWithReload(t, initialYAML, 150*time.Millisecond)
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)

	origSvc := registry.ServiceRegistry().Get("svc0")
	if origSvc == nil {
		t.Fatal("expected svc0 to be registered")
	}

	brokenYAML := fmt.Sprintf(`
log:
  output: none
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
  - name: svc_bad
    addr: 127.0.0.1:99999
    handler:
      type: http
    listener:
      type: tcp
`, apiListen, svc0Addr, svc1Addr)

	if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
		t.Fatalf("write broken config: %v", err)
	}

	// Wait for at least one auto-reload tick to execute and roll back.
	waitUntil(t, 3*time.Second, "auto-reload tick", func() error {
		cur := registry.ServiceRegistry().Get("svc0")
		if cur == nil || cur == origSvc {
			return fmt.Errorf("svc0 not yet reloaded by ticker")
		}
		return nil
	})

	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	assertNotListening(t, svc1Addr)

	raw, cfg, err := fetchConfigAPI(apiListen)
	if err != nil {
		t.Fatalf("GET /config after auto-reload rollback: %v", err)
	}
	if strings.Contains(raw, "svc_bad") || strings.Contains(raw, "svc1") {
		t.Fatalf("GET /config exposed rejected config after auto-reload:\n%s", raw)
	}
	if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
		t.Fatalf("GET /config services = %+v, want only svc0", cfg.Services)
	}
}

func writeSelfSignedCert(t *testing.T, dir, prefix string) (string, string) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"GOST Test"},
			CommonName:   "localhost",
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	keyBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}

	certPath := filepath.Join(dir, prefix+".crt")
	keyPath := filepath.Join(dir, prefix+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

func TestReloadConfigInvalidTLSPreservesRunningServicesAndState(t *testing.T) {
	cases := []struct {
		name           string
		initialMetrics bool
		reloadMetrics  bool
	}{
		{
			name:           "metrics_disabled_to_enabled",
			initialMetrics: false,
			reloadMetrics:  true,
		},
		{
			name:           "metrics_enabled_to_disabled",
			initialMetrics: true,
			reloadMetrics:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := startTestBackend(t)
			apiListen := freeTCPAddr(t)
			metricsListen := freeTCPAddr(t)
			svc0Addr := freeTCPAddr(t)
			svc1Addr := freeTCPAddr(t)

			certDir := t.TempDir()
			validCert, validKey := writeSelfSignedCert(t, certDir, "valid")
			missingCert := filepath.Join(certDir, "missing.crt")
			missingKey := filepath.Join(certDir, "missing.key")

			initialMetricsYAML := ""
			if tc.initialMetrics {
				initialMetricsYAML = fmt.Sprintf("metrics:\n  addr: %s\n", metricsListen)
			}

			initialYAML := fmt.Sprintf(`
log:
  output: none
  level: warn
tls:
  certFile: %s
  keyFile: %s
api:
  addr: %s
%sservices:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: alice
        password: secret
    listener:
      type: tcp
`, validCert, validKey, apiListen, initialMetricsYAML, svc0Addr)

			p, cfgPath := startTestProgram(t, initialYAML)

			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)
			waitUntil(t, 2*time.Second, "initial GET /config", func() error {
				_, cfg, err := fetchConfigAPI(apiListen)
				if err != nil {
					return err
				}
				if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
					return fmt.Errorf("unexpected initial services: %+v", cfg.Services)
				}
				return nil
			})
			if tc.initialMetrics {
				waitUntil(t, 2*time.Second, "initial metrics ready", func() error {
					resp, err := http.Get("http://" + metricsListen + "/metrics")
					if err != nil {
						return err
					}
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						return fmt.Errorf("metrics status %d", resp.StatusCode)
					}
					return nil
				})
			}

			origSvc := registry.ServiceRegistry().Get("svc0")
			if origSvc == nil {
				t.Fatal("expected svc0 to be registered")
			}
			origCfg := config.Global()
			if origCfg == nil {
				t.Fatal("expected non-nil global config")
			}
			origTLS := parsing.DefaultTLSConfig()
			if origTLS == nil {
				t.Fatal("expected non-nil default TLS config")
			}
			origLogger := logger.Default()
			if origLogger == nil {
				t.Fatal("expected non-nil default logger")
			}
			if origLogger.GetLevel() != logger.WarnLevel {
				t.Fatalf("initial logger level = %q, want %q", origLogger.GetLevel(), logger.WarnLevel)
			}
			if xmetrics.IsEnabled() != tc.initialMetrics {
				t.Fatalf("initial xmetrics.IsEnabled() = %t, want %t", xmetrics.IsEnabled(), tc.initialMetrics)
			}
			origAPI := p.srvApi
			origMetrics := p.srvMetrics

			reloadMetricsYAML := ""
			if tc.reloadMetrics {
				reloadMetricsYAML = fmt.Sprintf("metrics:\n  addr: %s\n", metricsListen)
			}

			// Reload changes logger level, metrics state, and services alongside an invalid TLS config.
			brokenYAML := fmt.Sprintf(`
log:
  output: none
  level: debug
tls:
  certFile: %s
  keyFile: %s
api:
  addr: %s
%sservices:
  - name: svc0
    addr: %s
    handler:
      type: http
      auth:
        username: bob
        password: newpass
    listener:
      type: tcp
  - name: svc1
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
`, missingCert, missingKey, apiListen, reloadMetricsYAML, svc0Addr, svc1Addr)

			if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
				t.Fatalf("write broken TLS config: %v", err)
			}

			err := p.reloadConfig()
			if err == nil {
				t.Fatal("expected reloadConfig to fail on nonexistent TLS cert/key, got nil")
			}

			// 1. Registered service instance must be the exact same pointer (not closed or recreated).
			svcs := registry.ServiceRegistry().GetAll()
			if len(svcs) != 1 || svcs["svc0"] != origSvc {
				t.Fatalf("svc0 instance changed on rejected TLS reload: got %p (count=%d), want %p", svcs["svc0"], len(svcs), origSvc)
			}

			// 2. Auxiliary listeners must not be closed or recreated.
			if p.srvApi != origAPI {
				t.Fatalf("API service instance changed on rejected TLS reload: got %p, want %p", p.srvApi, origAPI)
			}
			if p.srvMetrics != origMetrics {
				t.Fatalf("metrics service instance changed on rejected TLS reload: got %p, want %p", p.srvMetrics, origMetrics)
			}

			// 3. Global config, TLS config, default logger, and metrics-enabled state must be unchanged / restored.
			if !reflect.DeepEqual(config.Global(), origCfg) {
				t.Fatalf("config.Global() changed on rejected TLS reload: got %+v, want %+v", config.Global(), origCfg)
			}
			if parsing.DefaultTLSConfig() != origTLS {
				t.Fatalf("DefaultTLSConfig() changed on rejected TLS reload: got %p, want %p", parsing.DefaultTLSConfig(), origTLS)
			}
			if logger.Default() != origLogger {
				t.Fatalf("logger.Default() was not restored: got %p (level=%q), want %p (level=%q)",
					logger.Default(), logger.Default().GetLevel(), origLogger, origLogger.GetLevel())
			}
			if xmetrics.IsEnabled() != tc.initialMetrics {
				t.Fatalf("xmetrics.IsEnabled() = %t after rejected TLS reload, want %t", xmetrics.IsEnabled(), tc.initialMetrics)
			}

			// 4. Live loopback HTTP proxy must remain healthy with original auth and no zombie svc1.
			assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
			assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)
			assertNotListening(t, svc1Addr)

			raw, cfg, err := fetchConfigAPI(apiListen)
			if err != nil {
				t.Fatalf("GET /config after rejected TLS reload: %v", err)
			}
			if strings.Contains(raw, "missing.crt") || strings.Contains(raw, "svc1") {
				t.Fatalf("GET /config exposed rejected TLS config:\n%s", raw)
			}
			if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
				t.Fatalf("GET /config services = %+v, want only svc0", cfg.Services)
			}

			if tc.initialMetrics {
				resp, err := http.Get("http://" + metricsListen + "/metrics")
				if err != nil {
					t.Fatalf("GET /metrics after rejected TLS reload: %v", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
				}
			}
		})
	}
}

func TestReloadConfigJoinsRollbackError(t *testing.T) {
	apiListen := freeTCPAddr(t)
	metricsListen := freeTCPAddr(t)
	svc0Addr := freeTCPAddr(t)
	badAddr := freeTCPAddr(t)

	certDir := t.TempDir()
	cert1, key1 := writeSelfSignedCert(t, certDir, "initial")
	cert2, key2 := writeSelfSignedCert(t, certDir, "reload")

	initialYAML := fmt.Sprintf(`
log:
  output: none
  level: warn
tls:
  certFile: %s
  keyFile: %s
api:
  addr: %s
services:
  - name: svc0
    addr: %s
    handler:
      type: http
    listener:
      type: tcp
`, cert1, key1, apiListen, svc0Addr)

	p, cfgPath := startTestProgram(t, initialYAML)

	origCfg := config.Global()
	origTLS := parsing.DefaultTLSConfig()
	origLogger := logger.Default()
	origMetricsEnabled := xmetrics.IsEnabled()

	// Remove the initial cert/key so rollback's loader.Load(prevCfg) will fail.
	if err := os.Remove(cert1); err != nil {
		t.Fatalf("remove initial cert: %v", err)
	}
	if err := os.Remove(key1); err != nil {
		t.Fatalf("remove initial key: %v", err)
	}

	// Reload uses a valid TLS cert (so LoadWithStatus enters registry replacement, started == true),
	// then fails while parsing svc_bad, triggering rollback which also fails due to missing cert1.
	brokenYAML := fmt.Sprintf(`
log:
  output: none
  level: debug
tls:
  certFile: %s
  keyFile: %s
api:
  addr: %s
metrics:
  addr: %s
services:
  - name: svc_bad
    addr: %s
    handler:
      type: nonexistent
    listener:
      type: tcp
`, cert2, key2, apiListen, metricsListen, badAddr)

	if err := os.WriteFile(cfgPath, []byte(brokenYAML), 0o600); err != nil {
		t.Fatalf("write broken config: %v", err)
	}

	err := p.reloadConfig()
	if err == nil {
		t.Fatal("expected reloadConfig to return joined reload and rollback errors, got nil")
	}

	var multi interface{ Unwrap() []error }
	if !errors.As(err, &multi) {
		t.Fatalf("expected joined error implementing Unwrap() []error, got %T: %v", err, err)
	}
	if errs := multi.Unwrap(); len(errs) != 2 {
		t.Fatalf("joined error count = %d (%v), want 2", len(errs), errs)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected joined error to wrap rollback os.ErrNotExist, got: %v", err)
	}
	if !strings.Contains(err.Error(), "rollback config") {
		t.Fatalf("expected joined error to mention rollback config, got: %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("expected joined error to retain original load error, got: %v", err)
	}

	if !reflect.DeepEqual(config.Global(), origCfg) {
		t.Fatalf("config.Global() not restored after failed rollback: got %+v, want %+v", config.Global(), origCfg)
	}
	if logger.Default() != origLogger {
		t.Fatalf("logger.Default() not restored after failed rollback")
	}
	if xmetrics.IsEnabled() != origMetricsEnabled {
		t.Fatalf("xmetrics.IsEnabled() = %t, want %t", xmetrics.IsEnabled(), origMetricsEnabled)
	}
	if parsing.DefaultTLSConfig() != origTLS {
		t.Fatalf("DefaultTLSConfig() not restored after failed rollback")
	}
	if svcs := registry.ServiceRegistry().GetAll(); len(svcs) != 0 {
		t.Fatalf("expected empty ServiceRegistry after failed rollback, got %v", svcs)
	}
}
