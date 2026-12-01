package forwarderbs

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	log "github.com/sirupsen/logrus"
)

const (
	writeWait          = 10 * time.Second
	pongWait           = 60 * time.Second
	pingPeriod         = (pongWait * 9) / 10
	maxMessageSize     = 65536
	maxDialRedirect    = 5
	httpClientTimeout  = 30 * time.Second
	wsHandshakeTimeout = 10 * time.Second
	httpServerTimeout  = 15 * time.Second
)

// WSProxyEvents is the interface for analytics extraction on proxied messages.
type WSProxyEvents interface {
	OnUpstreamMessage(gatewayKey string, raw []byte, isBinary bool)
	OnDownstreamMessage(gatewayKey string, raw []byte, isBinary bool)
	SetDRTable(gatewayKey string, drTable DRTable)
}

// WSProxyConfig holds configuration for the WebSocket proxy.
type WSProxyConfig struct {
	liveAuthorizations       bool
	Logger                   log.FieldLogger
	ListenCertificate        *tls.Certificate
	UpstreamCAPEM, DataCAPEM []byte
	GatewayAuthorizations    []GatewayAuthorization
	CUPSMaxCredentialBytes   int

	PingInterval, PongTimeout time.Duration

	ProxyMode, PublicURI, GatewayAuthFile, LocalRouter, UpstreamAllowedOrigins, CUPSMode string
	InjectRouterIntoVersion                                                              bool

	ListenHost               string
	ListenPort               int
	ConnectURI               string
	ConnectDiscoveryURI      string // optional; full router-info WebSocket URI
	ConnectDiscoveryPath     string // optional; router-info path on connect-uri host (default /router-info)
	ConnectDataPath          string // optional; path for LNS data WebSocket (e.g. /tpe/lns when root returns HTML)
	ConnectDataURI           string // optional; full LNS data WebSocket URI (overrides connect-uri + connect-data-path when set)
	ConnectWSSubprotocol     string // optional, e.g. "lora.v2" for some LNS
	ListenTLSCert            string
	ListenTLSKey             string
	ConnectTLSCA             string
	ConnectTLSInsecure       bool
	ConnectDataTLSServerName string // optional; override TLS ServerName for data connection when server cert uses a different hostname (e.g. lns-tpw.thingpark.com)
	ConnectDataTLSCA         string // optional; CA file for data connection TLS (when LNS uses a different CA than connect-uri)
	ConnectDataTLSInsecure   bool   // if true, skip server certificate verification for data connection only (client cert still sent; use when LNS uses an internal/unknown CA)
	MaxStreams               int
	Events                   WSProxyEvents
	DebugDump                *DebugDumpWriter
	CertStore                *CertStore // optional: per-gateway client certs for CUPS upstream
	CertsUpstreamClientCert  bool       // if true, use proxy-issued client cert for CUPS when no server-issued; only when upstream trusts proxy CA
	Verbose                  bool       // if true, hexdump incoming/outgoing traffic (implies debug)
}

// WSProxy is the WebSocket man-in-the-middle proxy.
type WSProxy struct {
	routesMu  sync.Mutex
	routes    map[string]string
	pendingMu sync.Mutex
	pending   map[*websocket.Conn]struct{}
	admission chan struct{}
	root      context.Context
	cancel    context.CancelFunc

	authMu    sync.RWMutex
	lifetimes map[string]gatewayLifetime
	auth      *gatewayRegistry

	config   *WSProxyConfig
	server   *http.Server
	upgrader websocket.Upgrader
	sessions *sessionRegistry
}

// SetEvents sets the event handler for analytics (can be called after creation).
func (p *WSProxy) SetEvents(events WSProxyEvents) {
	p.config.Events = events
}

// session holds a gateway connection and its upstream connection.
type session struct {
	stats        sessionDiagnostics
	started      time.Time
	gatewayKey   string
	gatewayConn  *websocket.Conn
	upstreamConn *websocket.Conn
	config       *WSProxyConfig
	events       WSProxyEvents
	closeOnce    sync.Once
	done         chan struct{}
}

// logCertDetails logs certificate details at debug level.
func logCertDetails(prefix string, certs []*x509.Certificate) {
	if len(certs) == 0 || !log.IsLevelEnabled(log.DebugLevel) {
		return
	}
	for i, c := range certs {
		subj := ""
		if len(c.Subject.CommonName) > 0 {
			subj = c.Subject.CommonName
		} else {
			subj = c.Subject.String()
		}
		issuer := ""
		if len(c.Issuer.CommonName) > 0 {
			issuer = c.Issuer.CommonName
		} else {
			issuer = c.Issuer.String()
		}
		log.Debugf("[cert %s #%d] version=%d serial=%s subject=%q issuer=%q notBefore=%s notAfter=%s dns=%v",
			prefix, i+1, c.Version+1, c.SerialNumber.String(), subj, issuer,
			c.NotBefore.Format(time.RFC3339), c.NotAfter.Format(time.RFC3339), c.DNSNames)
	}
}

// loadAndLogCertsFromPEM parses PEM data, logs each certificate at debug level, returns certs.
func LoadAndLogCertsFromPEM(prefix string, pemData []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for len(pemData) > 0 {
		var block *pem.Block
		block, pemData = pem.Decode(pemData)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse cert: %w", err)
		}
		certs = append(certs, c)
	}
	logCertDetails(prefix, certs)
	return certs, nil
}

// dialer returns a WebSocket dialer for the upstream. If clientCert is non-nil it is used for TLS client auth
// (required by many LNS e.g. ThingPark for router-info and data WebSocket).
func (p *WSProxyConfig) dialer(cert *tls.Certificate) (*websocket.Dialer, error) {
	return p.dialerFor(cert, false)
}
func (p *WSProxyConfig) dialerFor(cert *tls.Certificate, data bool) (*websocket.Dialer, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if roots == nil {
		roots = x509.NewCertPool()
	}
	ca := p.ConnectTLSCA
	insecure := p.ConnectTLSInsecure
	name := ""
	if data {
		if p.ConnectDataTLSCA != "" {
			ca = p.ConnectDataTLSCA
		}
		insecure = insecure || p.ConnectDataTLSInsecure
		name = p.ConnectDataTLSServerName
	}
	raw := p.UpstreamCAPEM
	if data {
		if len(p.DataCAPEM) > 0 {
			raw = p.DataCAPEM
		} else if p.ConnectDataTLSCA != "" {
			raw = nil
		}
	}
	if ca != "" || len(raw) > 0 {
		var err error
		if len(raw) == 0 {
			raw, err = os.ReadFile(ca)
		}
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(raw) {
			return nil, fmt.Errorf("invalid upstream CA")
		}
	}
	conf := &tls.Config{RootCAs: roots, InsecureSkipVerify: insecure, ServerName: name, MinVersion: tls.VersionTLS12}
	if cert != nil {
		conf.Certificates = []tls.Certificate{*cert}
	}
	return &websocket.Dialer{HandshakeTimeout: wsHandshakeTimeout, TLSClientConfig: conf}, nil
}

// clientCertForGateway returns the TLS client cert to use for upstream (router-info / data) for the given gateway.
// Same precedence as in handleHTTPProxy: server-issued, then server-issued TC, then our-issued if CertsUpstreamClientCert.
func (p *WSProxyConfig) clientCertForGateway(gatewayID string) *tls.Certificate {
	if p.CertStore == nil || gatewayID == "" {
		return nil
	}
	if c, ok := p.CertStore.GetServerIssuedCert(gatewayID + "_tc"); ok {
		return c
	}
	if p.CertsUpstreamClientCert {
		c, _ := p.CertStore.GetOrCreateClientCert(gatewayID)
		return c
	}
	return nil
}
func (p *WSProxyConfig) clientCertForGatewayWebSocket(gatewayID string) *tls.Certificate {
	return p.clientCertForGateway(gatewayID)
}

type upstreamHandshakeError struct {
	status int
	err    error
}

func (e *upstreamHandshakeError) Error() string {
	return fmt.Sprintf("upstream handshake HTTP %d: %v", e.status, e.err)
}
func (p *WSProxyConfig) dialWithRedirects(d *websocket.Dialer, uri string, h http.Header) (*websocket.Conn, error) {
	return p.dialContextWithRedirects(context.Background(), d, uri, h)
}
func (p *WSProxyConfig) dialContextWithRedirects(ctx context.Context, d *websocket.Dialer, uri string, h http.Header) (*websocket.Conn, error) {
	for i := 0; i < maxDialRedirect; i++ {
		if !p.allowedUpstream(uri) {
			return nil, fmt.Errorf("upstream origin is not allowed")
		}
		c, resp, err := d.DialContext(ctx, uri, h)
		if err == nil {
			return c, nil
		}
		if resp == nil {
			return nil, err
		}
		resp.Body.Close()
		code := resp.StatusCode
		if code != 301 && code != 302 && code != 307 && code != 308 {
			return nil, &upstreamHandshakeError{status: code, err: err}
		}
		location := resp.Header.Get("Location")
		if location == "" {
			return nil, &upstreamHandshakeError{status: code, err: err}
		}
		base, e := url.Parse(uri)
		if e != nil {
			return nil, e
		}
		next, e := base.Parse(location)
		if e != nil {
			return nil, e
		}
		if next.Scheme == "https" {
			next.Scheme = "wss"
		} else if next.Scheme == "http" {
			next.Scheme = "ws"
		}
		uri = next.String()
	}
	return nil, fmt.Errorf("too many upstream redirects")
}

// injectRouterIntoVersionMessage adds "router" (EUI format) to a version message if missing, so the LNS can identify the gateway.
// Returns (modifiedJSON, true) when the message was a version message and router was injected, else (nil, false).
func injectRouterIntoVersionMessage(msg []byte, gatewayKey string) ([]byte, bool) {
	var m map[string]interface{}
	if err := json.Unmarshal(msg, &m); err != nil {
		return nil, false
	}
	if m["msgtype"] != "version" {
		return nil, false
	}
	if r, _ := m["router"].(string); r != "" {
		return nil, false
	}
	m["router"] = gatewayIDToEUIFormat(gatewayKey)
	out, err := json.Marshal(m)
	if err != nil {
		return nil, false
	}
	return out, true
}

// gatewayIDToEUIFormat returns a 16-char hex gateway ID as EUI-style with colons (e.g. b91a3108ac08317 -> b91a:3108:ac08:8317).
// Some LNS (e.g. ThingPark) expect this format in the URL or in the version message.
func gatewayIDToEUIFormat(gatewayID string) string {
	s := strings.ReplaceAll(gatewayID, ":", "")
	if len(s) != 16 {
		return gatewayID
	}
	var b strings.Builder
	for i := 0; i < 16; i += 4 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(s[i : i+4])
	}
	return b.String()
}

// appendRouterQuery appends ?router=gatewayID (or &router= if the URL already has a query) to the data URI.
// Some LNS (e.g. ThingPark) require the gateway identity in the URL; use EUI-style with colons when we only have normalized ID.
func appendRouterQuery(dataURI string, routerValue string) string {
	if routerValue == "" {
		return dataURI
	}
	u, err := url.Parse(dataURI)
	if err != nil {
		return dataURI
	}
	// Station's discovery URI parser requires a path before any query string;
	// otherwise it reads ?router=... as part of the port and rejects the URI.
	if u.Path == "" {
		u.Path = "/"
	}
	q := u.Query()
	q.Set("router", routerValue)
	u.RawQuery = q.Encode()
	return u.String()
}

// dataURI returns the single LNS data WebSocket URI: connect-data-uri if set, else connect-uri with optional connect-data-path.
func (p *WSProxyConfig) dataURI() (string, error) {
	if p.ConnectDataURI != "" {
		return strings.TrimSpace(p.ConnectDataURI), nil
	}
	base, err := url.Parse(p.ConnectURI)
	if err != nil {
		return "", fmt.Errorf("connect-uri: %w", err)
	}
	if p.ConnectDataPath != "" {
		path := p.ConnectDataPath
		if path[0] != '/' {
			path = "/" + path
		}
		base.Path = path
		base.RawPath = ""
	}
	return base.String(), nil
}

var errLNSProvisioningPending = errors.New("upstream LNS provisioning pending")

// In managed mode connect-uri is the CUPS bootstrap origin. It must not stand
// in for an LNS URI when CUPS has not provided one yet.
func (p *WSProxyConfig) dataURIForGateway(gatewayID string, record GatewayRecord) (string, error) {
	if p.CUPSMode == "managed" {
		if p.ConnectDataURI != "" {
			return p.dataURI()
		}
		if p.CertStore != nil {
			tc := record.State.TcURI
			if !p.liveAuthorizations {
				tc = p.CertStore.cupsState(gatewayID).TcURI
			}
			if tc != "" {
				config := *p
				config.ConnectURI = tc
				return config.dataURI()
			}
		}
		return "", errLNSProvisioningPending
	}
	if p.CertStore != nil && gatewayID != "" {
		if uri, ok := p.CertStore.GetGatewayDataURI(gatewayID); ok {
			return uri, nil
		}
	}
	return p.dataURI()
}

// NewWSProxy creates a new WebSocket proxy.
func NewWSProxy(config *WSProxyConfig) (*WSProxy, error) {
	if config.CUPSMaxCredentialBytes == 0 {
		config.CUPSMaxCredentialBytes = 16384
	}
	if config.ProxyMode == "" {
		config.ProxyMode = "local"
	}
	var registry *gatewayRegistry
	if config.ProxyMode == "shared" {
		var err error
		if config.liveAuthorizations && len(config.GatewayAuthorizations) == 0 {
			registry = &gatewayRegistry{}
		} else if config.GatewayAuthorizations != nil {
			registry, err = registryFromRecords(config.GatewayAuthorizations)
		} else {
			registry, err = loadGatewayRegistry(config.GatewayAuthFile)
		}
		if err != nil {
			return nil, err
		}
	}

	if config.MaxStreams < 1 {
		return nil, fmt.Errorf("max streams must be positive")
	}
	sessions := &sessionRegistry{items: make(map[string]*session), capacity: config.MaxStreams}
	root, cancel := context.WithCancel(context.Background())
	if config.PingInterval <= 0 {
		config.PingInterval = 20 * time.Second
	}
	if config.PongTimeout <= 0 {
		config.PongTimeout = 60 * time.Second
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}
	p := &WSProxy{
		config: config,
		routes: make(map[string]string), pending: make(map[*websocket.Conn]struct{}), admission: make(chan struct{}, config.MaxStreams), root: root, cancel: cancel,
		auth:     registry,
		upgrader: upgrader,
		sessions: sessions,
	}
	if err := p.validateManagedCUPS(); err != nil {
		return nil, fmt.Errorf("managed CUPS: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/router-info", p.handleRouterInfo)
	mux.HandleFunc("/", p.handleDataConnection)
	p.server = &http.Server{
		Addr:         net.JoinHostPort(config.ListenHost, strconv.Itoa(config.ListenPort)),
		Handler:      mux,
		ReadTimeout:  httpServerTimeout,
		WriteTimeout: httpServerTimeout,
	}
	return p, nil
}

// Start starts the HTTP server (blocking).
func (p *WSProxy) Start() error {
	instanceLogger(p.config.Logger).Infof("WebSocket proxy listening on %s", p.server.Addr)
	if p.config.ListenCertificate != nil || p.config.ListenTLSCert != "" {
		cert, err := p.listenCertificate()
		if err != nil {
			return fmt.Errorf("listen TLS: %w", err)
		}
		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
			ClientAuth:   tls.RequestClientCert,
			MinVersion:   tls.VersionTLS12,
		}
		listener, err := tls.Listen("tcp", p.server.Addr, tlsConfig)
		if err != nil {
			return err
		}
		return p.server.Serve(listener)
	}
	return p.server.ListenAndServe()
}

func (p *WSProxy) tcConnection(id string, record GatewayRecord, registry *gatewayRegistry, incoming http.Header, data bool) (*tls.Config, http.Header, error) {
	if !p.config.liveAuthorizations {
		conf, err := p.gatewayDialer(id, "tc", data)
		if err != nil {
			return nil, nil, err
		}
		return conf, p.upstreamHeaders(registry, id, "tc", incoming), nil
	}
	var issued *tls.Certificate
	if p.config.CertsUpstreamClientCert {
		cert, err := tls.X509KeyPair(record.Client.Cert, record.Client.Key)
		if err != nil {
			return nil, nil, err
		}
		issued = &cert
	}
	return p.recordConnection(record.TC, issued, registry.gateways[id].tcAuth, data)
}

// handleRouterInfo handles the discovery phase: forward request to LNS, rewrite uri in response to point to proxy.
func (p *WSProxy) handleRouterInfo(w http.ResponseWriter, r *http.Request) {
	if !p.admit(w) {
		return
	}
	defer p.release()
	gateway, err := p.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	p.track(gateway, true)
	defer func() { p.track(gateway, false); gateway.Close() }()
	gateway.SetReadLimit(maxMessageSize)
	_ = gateway.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))
	_, raw, err := gateway.ReadMessage()
	if err != nil {
		return
	}
	var req RouterInfoRequest
	if err = json.Unmarshal(raw, &req); err != nil {
		_ = gateway.WriteJSON(map[string]string{"error": "invalid router identity"})
		return
	}
	var snapshot GatewayRecord
	id, life, registry, err := p.admitRequest(r, req.Router, &snapshot)
	if err != nil {
		instanceLogger(p.config.Logger).Warn("LNS discovery gateway authorization rejected")
		_ = gateway.WriteJSON(map[string]string{"error": "gateway authorization rejected"})
		return
	}
	discovery := p.config.ConnectDiscoveryURI
	if discovery == "" {
		base := p.config.ConnectURI
		if p.config.CUPSMode == "managed" {
			base, err = p.config.dataURIForGateway(id, snapshot)
			if err != nil {
				instanceLogger(p.config.Logger).Warnf("%sLNS discovery waiting for upstream CUPS provisioning", gatewayLogPrefix(id))
				_ = gateway.WriteJSON(map[string]string{"error": errLNSProvisioningPending.Error()})
				return
			}
		} else if p.config.ConnectDataURI != "" {
			base = p.config.ConnectDataURI
		}
		u, e := url.Parse(base)
		if e != nil {
			return
		}
		path := p.config.ConnectDiscoveryPath
		if path == "" {
			path = "/router-info"
		}
		u.Path = "/" + strings.TrimPrefix(path, "/")
		u.RawPath = ""
		u.RawQuery = ""
		discovery = u.String()
	}
	tlsConfig, headers, err := p.tcConnection(id, snapshot, registry, r.Header, false)
	if err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery TLS configuration failed", gatewayLogPrefix(id))
		return
	}
	dialer := &websocket.Dialer{HandshakeTimeout: wsHandshakeTimeout, TLSClientConfig: tlsConfig}
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(life, wsHandshakeTimeout)
	defer cancel()
	instanceLogger(p.config.Logger).Infof("%sLNS discovery connecting origin=%s", gatewayLogPrefix(id), upstreamLogOrigin(discovery))
	upstream, err := p.config.dialContextWithRedirects(ctx, dialer, discovery, headers)
	if err != nil {
		var handshake *upstreamHandshakeError
		if errors.As(err, &handshake) && handshake.status == http.StatusNotFound {
			if p.config.CUPSMode == "managed" {
				if _, e := p.config.dataURIForGateway(id, snapshot); e != nil {
					instanceLogger(p.config.Logger).Warnf("%sLNS discovery HTTP 404 without an assigned data endpoint", gatewayLogPrefix(id))
					_ = gateway.WriteJSON(map[string]string{"error": errLNSProvisioningPending.Error()})
					return
				}
			}
			instanceLogger(p.config.Logger).Infof("%sLNS discovery returned HTTP 404; using configured data endpoint", gatewayLogPrefix(id))
			p.setAuthorizedRoute(life, id, "")
			_ = gateway.WriteJSON(RouterInfoResponse{Router: gatewayIDToEUIFormat(id), URI: appendRouterQuery(p.publicURI(), id)})
		} else {
			instanceLogger(p.config.Logger).Warnf("%sLNS discovery failed reason=%s", gatewayLogPrefix(id), upstreamFailureReason(err))
			_ = gateway.WriteJSON(map[string]string{"error": "upstream discovery failed"})
		}
		return
	}
	defer upstream.Close()
	stop := context.AfterFunc(life, func() { upstream.Close(); gateway.Close() })
	defer stop()
	_ = upstream.SetWriteDeadline(time.Now().Add(writeWait))
	_ = upstream.SetReadDeadline(time.Now().Add(wsHandshakeTimeout))
	upstream.SetReadLimit(maxMessageSize)
	if upstream.WriteMessage(websocket.TextMessage, raw) != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery request write failed", gatewayLogPrefix(id))
		return
	}
	_, response, err := upstream.ReadMessage()
	if err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery response read failed", gatewayLogPrefix(id))
		return
	}
	var info RouterInfoResponse
	if err := json.Unmarshal(response, &info); err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery returned an invalid response reason=%v", gatewayLogPrefix(id), err)
		_ = gateway.WriteJSON(map[string]string{"error": "invalid upstream discovery response"})
		return
	}
	if info.Error != "" {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery rejected by upstream", gatewayLogPrefix(id))
		p.setAuthorizedRoute(life, id, "")
		_ = gateway.WriteMessage(websocket.TextMessage, response)
		return
	}
	if (info.Router != "" && NormalizeGatewayID(info.Router) != id) || info.URI == "" || !p.config.allowedUpstream(info.URI) {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery returned an unapproved endpoint or mismatched router origin=%s", gatewayLogPrefix(id), upstreamLogOrigin(info.URI))
		_ = gateway.WriteJSON(map[string]string{"error": "unapproved discovery endpoint"})
		return
	}
	if !p.setAuthorizedRoute(life, id, info.URI) {
		return
	}
	instanceLogger(p.config.Logger).Infof("%sLNS discovery assigned origin=%s", gatewayLogPrefix(id), upstreamLogOrigin(info.URI))
	info.Router = gatewayIDToEUIFormat(id)
	info.URI = appendRouterQuery(p.publicURI(), id)
	if err := gateway.WriteJSON(info); err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS discovery response write failed", gatewayLogPrefix(id))
		return
	}
	instanceLogger(p.config.Logger).Infof("%sLNS discovery response sent public_origin=%s path=/", gatewayLogPrefix(id), upstreamLogOrigin(info.URI))
}

// isWebSocketUpgrade returns true if the request asks for a WebSocket upgrade.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") &&
		strings.Contains(strings.ToLower(strings.TrimSpace(r.Header.Get("Connection"))), "upgrade")
}

// gatewayLogPrefix returns a consistent prefix for gateway-specific logs (EUI/router or "?" if unknown).
func gatewayLogPrefix(gatewayEUI string) string {
	if gatewayEUI == "" {
		return "[gateway ?] "
	}
	return "[gateway " + gatewayEUI + "] "
}

func (p *WSProxy) handleDataConnection(w http.ResponseWriter, r *http.Request) {
	if !isWebSocketUpgrade(r) {
		p.handleHTTPProxy(w, r)
		return
	}
	var snapshot GatewayRecord
	id, life, registry, err := p.admitRequest(r, r.URL.Query().Get("router"), &snapshot)
	if err != nil {
		instanceLogger(p.config.Logger).Warn("LNS data gateway authorization rejected")
		http.Error(w, "gateway authorization rejected", http.StatusForbidden)
		return
	}
	if !p.admit(w) {
		return
	}
	released := false
	defer func() {
		if !released {
			p.release()
		}
	}()
	p.routesMu.Lock()
	uri := p.routes[id]
	p.routesMu.Unlock()
	if uri == "" {
		if p.config.CUPSMode == "managed" {
			uri, err = p.config.dataURIForGateway(id, snapshot)
		} else {
			uri, err = p.config.dataURI()
		}
		if errors.Is(err, errLNSProvisioningPending) {
			instanceLogger(p.config.Logger).Warnf("%sLNS data waiting for upstream CUPS provisioning", gatewayLogPrefix(id))
			http.Error(w, errLNSProvisioningPending.Error(), http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			http.Error(w, "invalid upstream", 502)
			return
		}
	}
	uri = appendRouterQuery(uri, gatewayIDToEUIFormat(id))
	tlsConfig, headers, err := p.tcConnection(id, snapshot, registry, r.Header, true)
	dialer := &websocket.Dialer{HandshakeTimeout: wsHandshakeTimeout, TLSClientConfig: tlsConfig}
	if err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS data TLS configuration failed", gatewayLogPrefix(id))
		http.Error(w, "upstream TLS configuration failed", 502)
		return
	}
	if p.config.ConnectWSSubprotocol != "" {
		dialer.Subprotocols = []string{p.config.ConnectWSSubprotocol}
	} else {
		dialer.Subprotocols = websocket.Subprotocols(r)
	}
	ctx, cancel := context.WithTimeout(life, wsHandshakeTimeout)
	defer cancel()
	instanceLogger(p.config.Logger).Infof("%sLNS data connecting origin=%s", gatewayLogPrefix(id), upstreamLogOrigin(uri))
	upstream, err := p.config.dialContextWithRedirects(ctx, dialer, uri, headers)
	if err != nil {
		instanceLogger(p.config.Logger).Warnf("%sLNS data connection failed reason=%s", gatewayLogPrefix(id), upstreamFailureReason(err))
		http.Error(w, "upstream handshake failed", 502)
		return
	}
	upgrader := p.upgrader
	for _, offered := range websocket.Subprotocols(r) {
		if offered == upstream.Subprotocol() {
			upgrader.Subprotocols = []string{offered}
			break
		}
	}
	gateway, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		upstream.Close()
		return
	}
	connection := &session{started: time.Now(), gatewayKey: id, gatewayConn: gateway, upstreamConn: upstream, config: p.config, events: p.config.Events, done: make(chan struct{})}
	p.authMu.RLock()
	var old *session
	admitted := false
	if life.Err() == nil {
		old, admitted = p.sessions.replace(id, connection)
	}
	p.authMu.RUnlock()
	if old != nil {
		old.close()
	}
	if !admitted {
		connection.close()
		return
	}
	instanceLogger(p.config.Logger).Infof("%sLNS data connected origin=%s", gatewayLogPrefix(id), upstreamLogOrigin(uri))
	// Admission limits pending handshakes, not the lifetime of established sessions.
	p.release()
	released = true
	go connection.upstreamPingLoop()
	go connection.gatewayToUpstream()
	go connection.upstreamToGateway()
	<-connection.done
	if p.sessions.RemoveCurrent(id, connection) {
		if events, ok := p.config.Events.(interface{ OnSessionClosed(string) }); ok {
			events.OnSessionClosed(id)
		}
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		if s.gatewayConn != nil {
			_ = s.gatewayConn.Close()
		}
		if s.upstreamConn != nil {
			_ = s.upstreamConn.Close()
		}
		s.logStatus("closed")
	})
}

// upstreamPingLoop sends WebSocket ping frames to the LNS periodically so the server (or load balancer) keeps the connection active. Delay the first ping so the version message is sent first; some LNS (e.g. ThingPark) may close the connection if they receive a ping before the expected first application message.
func (s *session) upstreamPingLoop() {
	ticker := time.NewTicker(s.config.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			for i, c := range []*websocket.Conn{s.gatewayConn, s.upstreamConn} {
				if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
					side := "gateway"
					if i == 1 {
						side = "upstream"
					}
					if !s.isClosed() {
						instanceLogger(s.config.Logger).Warnf("%s%s keepalive ping write failed age_s=%.1f", gatewayLogPrefix(s.gatewayKey), side, time.Since(s.started).Seconds())
					}
					s.close()
					return
				}
			}
		}
	}
}

func (s *session) gatewayToUpstream() {
	defer s.close()
	s.gatewayConn.SetReadLimit(maxMessageSize)
	s.installKeepalive(s.gatewayConn, "gateway")
	for {
		mt, msg, err := s.gatewayConn.ReadMessage()
		if err != nil {
			s.logReadFailure("gateway", err)
			break
		}
		s.gatewayConn.SetReadDeadline(time.Now().Add(s.config.PongTimeout))
		if s.config.DebugDump != nil {
			s.config.DebugDump.Write("up", s.gatewayKey, msg, mt == websocket.BinaryMessage)
		}
		if s.config.Verbose && len(msg) > 0 {
			dir := "text"
			if mt == websocket.BinaryMessage {
				dir = "binary"
			}
			instanceLogger(s.config.Logger).Debug(Hexdump(gatewayLogPrefix(s.gatewayKey)+"WS payload sent to LNS "+dir+" ", msg, 512))
		}
		// Some LNS (e.g. ThingPark) require the gateway identity in the first (version) message; inject "router" if missing.
		toSend := msg
		if s.config.InjectRouterIntoVersion && mt == websocket.TextMessage && len(msg) > 0 {
			if injected, ok := injectRouterIntoVersionMessage(msg, s.gatewayKey); ok {
				toSend = injected
			}
		}
		// Forward first so the tunnel is never blocked or broken by analytics logic.
		s.upstreamConn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := s.upstreamConn.WriteMessage(mt, toSend); err != nil {
			instanceLogger(s.config.Logger).Warnf("%supstream write: %v", gatewayLogPrefix(s.gatewayKey), err)
			break
		}
		s.recordForwarded("gateway", mt, msg)
		if s.events != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						instanceLogger(s.config.Logger).Warnf("%sOnUpstreamMessage panic (tunnel unaffected): %v", gatewayLogPrefix(s.gatewayKey), r)
					}
				}()
				s.events.OnUpstreamMessage(s.gatewayKey, msg, mt == websocket.BinaryMessage)
			}()
		}
	}
}

func (s *session) upstreamToGateway() {
	defer s.close()
	s.upstreamConn.SetReadLimit(maxMessageSize)
	s.installKeepalive(s.upstreamConn, "upstream")
	for {
		mt, msg, err := s.upstreamConn.ReadMessage()
		if err != nil {
			if s.isClosed() {
				return
			}
			s.logReadFailure("upstream", err)
			if ce, ok := err.(*websocket.CloseError); ok {
				// Forward close to gateway so the station sees a clean close with LNS code/reason
				code := ce.Code
				if code == 1005 || code == 1006 || code == 1015 {
					code = websocket.CloseGoingAway
				}
				payload := websocket.FormatCloseMessage(code, ce.Text)
				_ = s.gatewayConn.WriteControl(websocket.CloseMessage, payload, time.Now().Add(writeWait))
			}
			break
		}
		s.upstreamConn.SetReadDeadline(time.Now().Add(s.config.PongTimeout))
		if s.config.DebugDump != nil {
			s.config.DebugDump.Write("dn", s.gatewayKey, msg, mt == websocket.BinaryMessage)
		}
		if s.config.Verbose && len(msg) > 0 {
			dir := "text"
			if mt == websocket.BinaryMessage {
				dir = "binary"
			}
			instanceLogger(s.config.Logger).Debug(Hexdump(gatewayLogPrefix(s.gatewayKey)+"WS reply from LNS "+dir+" ", msg, 512))
		}
		// Forward first so the tunnel is never blocked or broken by analytics logic.
		s.gatewayConn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := s.gatewayConn.WriteMessage(mt, msg); err != nil {
			instanceLogger(s.config.Logger).Warnf("%sgateway write: %v", gatewayLogPrefix(s.gatewayKey), err)
			break
		}
		s.recordForwarded("upstream", mt, msg)
		if s.events != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						instanceLogger(s.config.Logger).Warnf("%sOnDownstreamMessage panic (tunnel unaffected): %v", gatewayLogPrefix(s.gatewayKey), r)
					}
				}()
				s.events.OnDownstreamMessage(s.gatewayKey, msg, mt == websocket.BinaryMessage)
			}()
		}
	}
}

// DebugDumpWriter writes traffic for debugging.
type DebugDumpWriter struct {
	w         io.Writer
	mu        sync.Mutex
	remaining int64
}

// NewDebugDumpWriter creates a debug dump writer.
func NewDebugDumpWriter(w io.Writer, limit int64) *DebugDumpWriter {
	return &DebugDumpWriter{w: w, remaining: limit}
}

// Write appends a raw traffic record within the lifetime byte budget.
func (d *DebugDumpWriter) Write(direction, key string, payload []byte, binary bool) {
	if d == nil || d.w == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.remaining <= 0 {
		return
	}
	b := bytes.Buffer{}
	b.WriteString(direction)
	b.WriteString(":")
	b.WriteString(key)
	b.WriteString(":")
	b.WriteString(string(payload))
	if binary {
		b.WriteString(":bin")
	}
	b.WriteString("\n")
	p := b.Bytes()
	if int64(len(p)) > d.remaining {
		p = p[:d.remaining]
	}
	n, err := d.w.Write(p)
	d.remaining -= int64(n)
	if err != nil {
		d.remaining = 0
	}
}

// Shutdown closes hijacked WebSockets as well as ordinary HTTP connections.
func (p *WSProxy) Shutdown(ctx context.Context) error {
	p.cancel()
	p.pendingMu.Lock()
	for c := range p.pending {
		c.Close()
	}
	p.pendingMu.Unlock()
	p.sessions.CloseAll()
	return p.server.Shutdown(ctx)
}

func (p *WSProxy) listenCertificate() (tls.Certificate, error) {
	if p.config.ListenCertificate != nil {
		return *p.config.ListenCertificate, nil
	}
	return tls.LoadX509KeyPair(p.config.ListenTLSCert, p.config.ListenTLSKey)
}
func (p *WSProxy) Handler() http.Handler { return p.server.Handler }
func (p *WSProxy) TLSConfig() *tls.Config {
	c, e := p.listenCertificate()
	if e != nil {
		return nil
	}
	return &tls.Config{Certificates: []tls.Certificate{c}, ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
}

func (p *WSProxy) setAuthorizedRoute(life context.Context, id, uri string) bool {
	p.authMu.RLock()
	defer p.authMu.RUnlock()
	if life.Err() != nil {
		return false
	}
	p.setRoute(id, uri)
	return true
}
