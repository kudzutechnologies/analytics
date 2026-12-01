package forwarderbs

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBootstrapRegistersIngressCertificate(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new registry"
		if existing {
			name = "existing registry"
		}
		t.Run(name, func(t *testing.T) {
			store, err := fixtureCertStore(t.TempDir(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			c := *store.IssuerConfig
			c.BootstrapGW = "01-02-03-04-05-06-07-08"
			c.BootstrapDir = filepath.Join(t.TempDir(), "bootstrap")
			c.GatewayAuthFile = filepath.Join(t.TempDir(), "gateways.json")
			oldPin := strings.Repeat("a", 64)
			if existing {
				token := filepath.Join(filepath.Dir(c.GatewayAuthFile), "token")
				if err = os.WriteFile(token, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
				manifest := gatewayManifest{Version: 1, Gateways: []*gatewayAccess{
					{Router: "0102030405060708", Pins: []string{oldPin}, IngressTokenFile: "token", TCTokenFile: "token", CUPSTokenFile: "token"},
					{Router: "1122334455667788", Pins: []string{strings.Repeat("b", 64)}},
				}}
				raw, _ := json.Marshal(manifest)
				if err = os.WriteFile(c.GatewayAuthFile, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = ExportGatewayBootstrap(c); err != nil {
				t.Fatal(err)
			}
			certPEM, err := os.ReadFile(filepath.Join(c.BootstrapDir, "0102030405060708", "cups.crt"))
			if err != nil {
				t.Fatal(err)
			}
			block, _ := pem.Decode(certPEM)
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := loadGatewayRegistry(c.GatewayAuthFile)
			if err != nil {
				t.Fatal(err)
			}
			req := &http.Request{Header: make(http.Header), TLS: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}}
			if id, err := registry.authorize(req, "0102030405060708", nil); err != nil || id != "0102030405060708" {
				t.Fatalf("bootstrap certificate not authorized: %s %v", id, err)
			}
			manifest, err := readGatewayManifest(c.GatewayAuthFile)
			if err != nil {
				t.Fatal(err)
			}
			entry := manifest.Gateways[0]
			wantPins := 1
			if existing {
				wantPins = 2
				if len(manifest.Gateways) != 2 || entry.IngressTokenFile != "token" || entry.TCTokenFile != "token" || entry.CUPSTokenFile != "token" || entry.Pins[0] != oldPin {
					t.Fatalf("existing settings changed: %+v", entry)
				}
				if manifest.Gateways[1].Router != "1122334455667788" {
					t.Fatal("unrelated gateway changed")
				}
			}
			pin := entry.Pins[len(entry.Pins)-1]
			if err = registerGatewayBootstrap(c.GatewayAuthFile, GatewayBootstrap{EUI: "0102030405060708", Pin: pin}); err != nil {
				t.Fatal(err)
			}
			manifest, err = readGatewayManifest(c.GatewayAuthFile)
			if err != nil || len(manifest.Gateways[0].Pins) != wantPins {
				t.Fatalf("duplicate pin or read failure: %v", err)
			}
			st, err := os.Stat(c.GatewayAuthFile)
			if err != nil || st.Mode().Perm() != 0600 {
				t.Fatalf("manifest permissions: %v", err)
			}
		})
	}
}

func TestBootstrapRegistryFailureCleansExport(t *testing.T) {
	store, err := fixtureCertStore(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	c := *store.IssuerConfig
	c.BootstrapGW = "0102030405060708"
	c.BootstrapDir = filepath.Join(t.TempDir(), "bootstrap")
	c.GatewayAuthFile = filepath.Join(t.TempDir(), "gateways.json")
	original := []byte(`{"version":99,"gateways":[]}`)
	if err = os.WriteFile(c.GatewayAuthFile, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err = ExportGatewayBootstrap(c); err == nil {
		t.Fatal("export accepted invalid manifest")
	}
	if _, err = os.Stat(filepath.Join(c.BootstrapDir, c.BootstrapGW)); !os.IsNotExist(err) {
		t.Fatalf("failed export left credential files: %v", err)
	}
	after, err := os.ReadFile(c.GatewayAuthFile)
	if err != nil || string(after) != string(original) {
		t.Fatalf("manifest overwritten: %v", err)
	}
}
