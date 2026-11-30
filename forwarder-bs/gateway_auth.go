package forwarderbs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// ErrNoAuthorizedGateways indicates that shared mode has no configured gateways.
// Callers may treat this as a setup condition rather than a startup failure.
var ErrNoAuthorizedGateways = errors.New("gateway authorization registry is empty; add a gateway and restart")

// createEmptyGatewayRegistry publishes a complete private manifest without
// replacing an existing file, including one created concurrently.
func createEmptyGatewayRegistry(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gateways-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(`{
  "version": 1,
  "gateways": []
}
`); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); os.IsExist(err) {
		return nil
	}
	return err
}

type gatewayAccess struct {
	Router           string   `json:"router"`
	Pins             []string `json:"client_cert_sha256"`
	IngressTokenFile string   `json:"ingress_token_file"`
	TCTokenFile      string   `json:"upstream_tc_token_file"`
	CUPSTokenFile    string   `json:"upstream_cups_token_file"`
	digest           [32]byte
	hasToken         bool
	tcAuth, cupsAuth string
}
type gatewayRegistry struct {
	gateways map[string]*gatewayAccess
	pins     map[string]string
}

func readAuthFile(path, base string) (string, error) {
	if path == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return "", e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("token file requires private permissions")
	}
	b, e := io.ReadAll(io.LimitReader(f, 8193))
	if e != nil {
		return "", e
	}
	if len(b) > 8192 {
		return "", fmt.Errorf("token too large")
	}
	token := strings.TrimSpace(string(b))
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return "", fmt.Errorf("invalid token")
	}
	if !strings.Contains(token, " ") {
		token = "Bearer " + token
	}
	return token, nil
}

type gatewayManifest struct {
	Version  int              `json:"version"`
	Gateways []*gatewayAccess `json:"gateways"`
}

func readGatewayManifest(path string) (*gatewayManifest, error) {
	f, e := os.Open(path)
	if os.IsNotExist(e) && path != "" {
		if e = createEmptyGatewayRegistry(path); e != nil {
			return nil, fmt.Errorf("create gateway authorization manifest: %w", e)
		}
		f, e = os.Open(path)
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return nil, fmt.Errorf("authorization manifest must be a regular file of at most 1 MiB")
	}
	var input gatewayManifest
	dec := json.NewDecoder(io.LimitReader(f, 1<<20))
	dec.DisallowUnknownFields()
	if e = dec.Decode(&input); e != nil {
		return nil, e
	}
	var extra interface{}
	if dec.Decode(&extra) != io.EOF {
		return nil, fmt.Errorf("trailing authorization data")
	}
	if input.Version != 1 || len(input.Gateways) > 4096 {
		return nil, fmt.Errorf("invalid gateway authorization manifest")
	}
	return &input, nil
}

func loadGatewayRegistry(path string) (*gatewayRegistry, error) {
	manifest, err := readGatewayManifest(path)
	if err != nil {
		return nil, err
	}
	return registryFromManifest(manifest, path)
}

func registryFromManifest(input *gatewayManifest, path string) (*gatewayRegistry, error) {
	if len(input.Gateways) == 0 {
		return nil, fmt.Errorf("%s: %w", path, ErrNoAuthorizedGateways)
	}
	r := &gatewayRegistry{gateways: make(map[string]*gatewayAccess), pins: make(map[string]string)}
	for _, entry := range input.Gateways {
		if entry == nil {
			return nil, fmt.Errorf("null gateway authorization entry")
		}
		id, e := ParseGatewayID(entry.Router)
		if e != nil {
			return nil, e
		}
		entry.Router = id
		if r.gateways[id] != nil {
			return nil, fmt.Errorf("duplicate gateway")
		}
		for _, pin := range entry.Pins {
			pin = strings.ToLower(pin)
			b, e := hex.DecodeString(pin)
			if e != nil || len(b) != 32 {
				return nil, fmt.Errorf("invalid certificate SHA256 pin")
			}
			if _, exists := r.pins[pin]; exists {
				return nil, fmt.Errorf("duplicate certificate pin")
			}
			r.pins[pin] = id
		}
		token, e := readAuthFile(entry.IngressTokenFile, filepath.Dir(path))
		if e != nil {
			return nil, e
		}
		if token != "" {
			entry.digest = sha256.Sum256([]byte(token))
			entry.hasToken = true
			for _, other := range r.gateways {
				if other.hasToken && other.digest == entry.digest {
					return nil, fmt.Errorf("duplicate ingress token")
				}
			}
		}
		if len(entry.Pins) == 0 && !entry.hasToken {
			return nil, fmt.Errorf("gateway requires ingress proof")
		}
		entry.tcAuth, e = readAuthFile(entry.TCTokenFile, filepath.Dir(path))
		if e != nil {
			return nil, e
		}
		entry.cupsAuth, e = readAuthFile(entry.CUPSTokenFile, filepath.Dir(path))
		if e != nil {
			return nil, e
		}
		r.gateways[id] = entry
	}
	return r, nil
}
func (r *gatewayRegistry) authorize(req *http.Request, claimed string, store *CertStore) (string, error) {
	if req.TLS == nil {
		return "", fmt.Errorf("shared access requires TLS")
	}
	certID, tokenID := "", ""
	if len(req.TLS.PeerCertificates) > 0 {
		cert := req.TLS.PeerCertificates[0]
		now := time.Now()
		if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			return "", fmt.Errorf("expired ingress certificate")
		}
		usage := len(cert.ExtKeyUsage) == 0
		for _, u := range cert.ExtKeyUsage {
			usage = usage || u == x509.ExtKeyUsageClientAuth || u == x509.ExtKeyUsageAny
		}
		if !usage {
			return "", fmt.Errorf("certificate is not valid for client authentication")
		}
		digest := sha256.Sum256(cert.Raw)
		certID = r.pins[hex.EncodeToString(digest[:])]
		if certID == "" && store != nil {
			candidate := NormalizeGatewayID(claimed)
			if candidate == "" {
				candidate = NormalizeGatewayID(cert.Subject.CommonName)
			}
			if r.gateways[candidate] != nil {
				stored, err := store.loadGatewayCert(candidate)
				if err == nil && len(stored.Certificate) > 0 && bytes.Equal(stored.Certificate[0], cert.Raw) {
					certID = candidate
				}
			}
		}
		if certID == "" {
			return "", fmt.Errorf("unregistered ingress certificate")
		}
	}
	auth := req.Header.Get("Authorization")
	if auth != "" {
		if len(auth) > 8192 {
			return "", fmt.Errorf("authorization too large")
		}
		digest := sha256.Sum256([]byte(auth))
		for id, entry := range r.gateways {
			if entry.hasToken && subtle.ConstantTimeCompare(digest[:], entry.digest[:]) == 1 {
				tokenID = id
			}
		}
		if tokenID == "" {
			return "", fmt.Errorf("unregistered ingress token")
		}
	}
	id := certID
	if id == "" {
		id = tokenID
	}
	if id == "" || (certID != "" && tokenID != "" && certID != tokenID) {
		return "", fmt.Errorf("gateway authentication required")
	}
	if claimed != "" {
		canonical, e := ParseGatewayID(claimed)
		if e != nil || canonical != id {
			return "", fmt.Errorf("router differs from authenticated gateway")
		}
	}
	return id, nil
}

// admission snapshots immutable credentials. Its lifetime ends on rotation or revocation.
func (p *WSProxy) authorizeRequest(req *http.Request, claimed string) (string, context.Context, *gatewayRegistry, error) {
	return p.admitRequest(req, claimed, nil)
}
func (p *WSProxy) admitRequest(req *http.Request, claimed string, snapshot *GatewayRecord) (string, context.Context, *gatewayRegistry, error) {
	p.authMu.RLock()
	registry := p.auth
	p.authMu.RUnlock()

	id, e := p.authorizeIdentity(registry, req, claimed)
	if e != nil {
		return "", nil, nil, e
	}
	if s := p.config.CertStore; s != nil && s.Persistence != nil {
		record, e := s.Persistence.Load(req.Context(), id)
		if p.config.liveAuthorizations {
			if snapshot != nil {
				*snapshot = record
			}
			if e != nil {
				return "", nil, nil, e
			}
			if req.TLS != nil && len(req.TLS.PeerCertificates) > 0 {
				leaf, _ := pem.Decode(record.Client.Cert)
				if leaf == nil || leaf.Type != "CERTIFICATE" || !bytes.Equal(leaf.Bytes, req.TLS.PeerCertificates[0].Raw) {
					return "", nil, nil, errors.New("gateway certificate changed")
				}
			}
		}
		if e != nil && !errors.Is(e, ErrNotFound) {
			return "", nil, nil, e
		}
	}
	ctx := p.root
	if p.config.liveAuthorizations {
		p.authMu.RLock()
		defer p.authMu.RUnlock()
		if registry.gateways[id] != p.auth.gateways[id] {
			return "", nil, nil, errors.New("authorization changed")
		}
		ctx = p.lifetimes[id].ctx
	}
	return id, ctx, registry, nil
}

type gatewayLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (p *WSProxy) authorizeIdentity(registry *gatewayRegistry, req *http.Request, claimed string) (string, error) {
	if registry != nil {
		if p.config.liveAuthorizations {
			return registry.authorize(req, claimed, nil)
		}
		return registry.authorize(req, claimed, p.config.CertStore)
	}
	if claimed == "" {
		claimed = p.config.LocalRouter
	}
	return ParseGatewayID(claimed)
}
func (p *WSProxy) upstreamHeaders(registry *gatewayRegistry, id, purpose string, in http.Header) http.Header {
	h := make(http.Header)
	if registry == nil {
		if v := in.Get("Authorization"); v != "" {
			h.Set("Authorization", v)
		}
	} else if entry := registry.gateways[id]; entry != nil {
		v := entry.tcAuth
		if purpose == "cups" {
			v = entry.cupsAuth
		}
		if v != "" {
			h.Set("Authorization", v)
		}
	}
	if p.config.CertStore != nil {
		suffix := id
		if purpose == "tc" {
			suffix += "_tc"
		}
		if _, err := p.config.CertStore.upstreamCredential(suffix); err == nil {
			h.Del("Authorization")
			if token := p.config.CertStore.upstreamToken(suffix); token != "" {
				h.Set("Authorization", token)
			}
		}
	}
	return h
}
func upstreamOrigin(raw string) string {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil {
		return ""
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "wss" {
			port = "443"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
func (c *WSProxyConfig) allowedUpstream(raw string) bool {
	origin := upstreamOrigin(raw)
	if origin == "" {
		return false
	}
	values := []string{c.ConnectURI, c.ConnectDataURI, c.ConnectDiscoveryURI}
	values = append(values, strings.Split(c.UpstreamAllowedOrigins, ",")...)
	for _, v := range values {
		if upstreamOrigin(strings.TrimSpace(v)) == origin {
			return true
		}
	}
	return false
}

// GatewayAuthorization supplies authorization without token files.
type GatewayAuthorization struct {
	Router       string
	Pins         []string
	IngressToken string
	TCAuth       string
	CUPSAuth     string
}

func registryFromRecords(records []GatewayAuthorization) (*gatewayRegistry, error) {
	if len(records) == 0 {
		return nil, ErrNoAuthorizedGateways
	}
	r := &gatewayRegistry{gateways: map[string]*gatewayAccess{}, pins: map[string]string{}}
	for _, v := range records {
		id, e := ParseGatewayID(v.Router)
		if e != nil {
			return nil, e
		}
		if r.gateways[id] != nil {
			return nil, fmt.Errorf("duplicate gateway")
		}
		a := &gatewayAccess{Router: id, tcAuth: v.TCAuth, cupsAuth: v.CUPSAuth}
		for _, pin := range v.Pins {
			pin = strings.ToLower(pin)
			b, e := hex.DecodeString(pin)
			if e != nil || len(b) != 32 {
				return nil, fmt.Errorf("invalid pin")
			}
			a.Pins = append(a.Pins, pin)
			if r.pins[pin] != "" {
				return nil, fmt.Errorf("duplicate pin")
			}
			r.pins[pin] = id
		}
		sort.Strings(a.Pins)
		if v.IngressToken != "" {
			a.hasToken = true
			a.digest = sha256.Sum256([]byte(v.IngressToken))
			for _, other := range r.gateways {
				if other.hasToken && other.digest == a.digest {
					return nil, fmt.Errorf("duplicate ingress token")
				}
			}
		}
		if len(v.Pins) == 0 && !a.hasToken {
			return nil, fmt.Errorf("gateway requires ingress proof")
		}
		r.gateways[id] = a
	}
	return r, nil
}

// registerGatewayBootstrap adds ingress proof without replacing existing pins or
// changing token file settings. Publish the manifest only after full validation.
func registerGatewayBootstrap(path string, b GatewayBootstrap) error {
	manifest, err := readGatewayManifest(path)
	if err != nil {
		return err
	}
	var match *gatewayAccess
	for _, entry := range manifest.Gateways {
		if entry != nil && NormalizeGatewayID(entry.Router) == b.EUI {
			match = entry
			break
		}
	}
	if match == nil {
		match = &gatewayAccess{Router: b.EUI}
		manifest.Gateways = append(manifest.Gateways, match)
	}
	found := false
	for _, pin := range match.Pins {
		if strings.EqualFold(pin, b.Pin) {
			found = true
			break
		}
	}
	if !found {
		match.Pins = append(match.Pins, b.Pin)
	}
	if len(manifest.Gateways) > 4096 {
		return fmt.Errorf("too many authorized gateways")
	}
	if _, err = registryFromManifest(manifest, path); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) > 1<<20 {
		return fmt.Errorf("authorization manifest exceeds 1 MiB")
	}
	return atomicCredentialWrite(path, raw)
}

// ReplaceGatewayAuthorizations atomically installs credentials and disconnects affected sessions.
// The caller must opt into LiveAuthorizations when constructing the forwarder.
func (f *Forwarder) ReplaceGatewayAuthorizations(records []GatewayAuthorization) error {
	p := f.proxy
	if !p.config.liveAuthorizations {
		return errors.New("live authorization is disabled")
	}
	next := &gatewayRegistry{}
	if len(records) > 0 {
		var err error
		next, err = registryFromRecords(records)
		if err != nil {
			return err
		}
	}
	p.authMu.Lock()
	var closing []*session
	if p.lifetimes == nil {
		p.lifetimes = make(map[string]gatewayLifetime)
	}
	old := p.auth
	p.auth = next
	for id, entry := range old.gateways {
		if !reflect.DeepEqual(entry, next.gateways[id]) {
			if life, ok := p.lifetimes[id]; ok {
				life.cancel()
				delete(p.lifetimes, id)
			}
			p.setRoute(id, "")
			if s, ok := p.sessions.Get(id); ok {
				closing = append(closing, s)
			}
		}
	}
	for id, entry := range next.gateways {
		if _, ok := p.lifetimes[id]; ok {
			next.gateways[id] = old.gateways[id]
			continue
		}
		ctx, cancel := context.WithCancel(p.root)
		p.lifetimes[id] = gatewayLifetime{ctx, cancel}
		next.gateways[id] = entry
	}
	p.authMu.Unlock()
	for _, s := range closing {
		s.close()
	}
	return nil
}
