//go:build unix

package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-gost/x/registry"
)

func TestReloadViaSIGHUPRollback(t *testing.T) {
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

	_, cfgPath := startTestProgram(t, initialYAML)

	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	waitUntil(t, 2*time.Second, "initial GET /config", func() error {
		_, cfg, err := fetchConfigAPI(apiListen)
		if err != nil {
			return err
		}
		if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
			return fmt.Errorf("unexpected services: %+v", cfg.Services)
		}
		return nil
	})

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

	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}

	// Wait until SIGHUP reload has executed (svc0 instance in registry is replaced).
	waitUntil(t, 3*time.Second, "SIGHUP reload attempt", func() error {
		cur := registry.ServiceRegistry().Get("svc0")
		if cur == nil || cur == origSvc {
			return fmt.Errorf("svc0 not yet reloaded")
		}
		return nil
	})

	// After rollback, svc0 must keep serving with original auth, svc1 must not listen,
	// and GET /config must remain unchanged.
	assertProxyOK(t, svc0Addr, "alice", "secret", backend.URL)
	assertProxyAuthRejected(t, svc0Addr, "bob", "newpass", backend.URL)
	assertNotListening(t, svc1Addr)

	raw, cfg, err := fetchConfigAPI(apiListen)
	if err != nil {
		t.Fatalf("GET /config after SIGHUP rollback: %v", err)
	}
	if strings.Contains(raw, "svc_bad") || strings.Contains(raw, "svc1") {
		t.Fatalf("GET /config exposed rejected config after SIGHUP:\n%s", raw)
	}
	if len(cfg.Services) != 1 || cfg.Services[0].Name != "svc0" {
		t.Fatalf("GET /config services = %+v, want only svc0", cfg.Services)
	}
}
