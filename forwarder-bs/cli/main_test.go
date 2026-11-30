package main

import (
	"bytes"
	log "github.com/sirupsen/logrus"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptyRegistryWarnsAndExits(t *testing.T) {
	oldArgs := os.Args
	defer func() { os.Args = oldArgs }()
	logger := log.StandardLogger()
	oldOut := logger.Out
	oldLevel := logger.Level
	defer func() { logger.SetOutput(oldOut); logger.SetLevel(oldLevel) }()
	var output bytes.Buffer
	logger.SetOutput(&output)
	t.Setenv("CONFIG", "")
	t.Setenv("LOG_FILE", "")
	path := filepath.Join(t.TempDir(), "gateways.json")
	os.Args = []string{"kudzu-forwarder-bs", "--proxy-mode=shared", "--listen-host=0.0.0.0", "--public-uri=wss://example.test:8090", "--listen-tls-cert=unused.crt", "--listen-tls-key=unused.key", "--gateway-auth-file=" + path, "--connect-uri=wss://lns.example.test", "--client-id=fixture", "--client-key=fixture", "--server-side=true"}
	if code := runMain(); code != 0 {
		t.Fatalf("exit=%d logs=%s", code, output.String())
	}
	if !strings.Contains(output.String(), "level=warning") || !strings.Contains(output.String(), "registry is empty") {
		t.Fatalf("missing warning: %s", output.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := os.WriteFile(path, []byte("malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := runMain(); code != 1 {
		t.Fatalf("malformed registry exit=%d", code)
	}
}
