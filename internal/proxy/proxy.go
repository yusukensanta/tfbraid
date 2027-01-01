// Package proxy is layer 2 of DESIGN.md 13.5: an HTTPS proxy in the job, with
// a certificate authority of its own for one run, through which the engine of
// a plan sends its calls, so that tfbraid learns which real objects were read.
//
// What it keeps of a call is the service, the type, and the ID of an object
// that was asked about. Nothing of headers or bodies is stored or logged, and
// the calls go on as they came. It refuses no call: that would be layer 3.
//
// It intercepts only the hosts whose calls it can decode (decode.go). Every
// other connection is passed on as a tunnel that it cannot read.
package proxy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"syscall"
	"time"
)

// MaxReads is how many different objects one run keeps. Each becomes claims in
// the report and, at an apply, in the coordinator, where the conflict check of
// every other transaction reads them. 3000 reads are at most some 12,000
// claims, about what DESIGN.md 13.5 has measured for 2,000 writes (2.2 MB, under
// a quarter of a second to reserve). A run that reads more holds the whole
// state.
const MaxReads = 3000

const (
	// maxID is the longest name or ID that is kept. No object of the services
	// that are decoded has a longer one: an ARN has 2048 characters at most.
	maxID = 2048
	// maxLeaves bounds the certificates that are kept for hosts.
	maxLeaves = 256
	// Lifetime is how long the certificates of a run are good, and so how long
	// an observed plan may take. It is twice the longest job on a runner that
	// GitHub hosts.
	Lifetime = 12 * time.Hour
	// applyLifetime is that of the run of an apply, which nothing may cut off:
	// a certificate that ran out would fail every call that is left. It is
	// more than the longest job on a runner of one's own, five days.
	applyLifetime = 7 * 24 * time.Hour
)

// formDeadline is how long a client has to send the body of a call that is
// decoded. A test shortens it.
var formDeadline = 30 * time.Second

// How long the proxy waits for a tunnel to open, the answer of a proxy of the
// job to CONNECT included, and for a server to begin its answer to a call that
// was sent on. A test shortens them.
var (
	tunnelDeadline = 30 * time.Second
	answerDeadline = 5 * time.Minute
)

// Options says how the proxy reaches the servers. The zero value goes by the
// environment of this process.
type Options struct {
	// Bundle is the content of the job's own bundle of certificates
	// (AWS_CA_BUNDLE), or nil. With it, the servers are verified with its
	// certificates alone, as the AWS SDK verifies them; without it, with those
	// of the system.
	Bundle []byte
	// Transport sends the intercepted calls on. Nil is a transport with the
	// proxy of the environment. A test sends them to a stand-in.
	Transport http.RoundTripper
	// Dial opens the tunnels. Nil dials, through the proxy of the environment.
	Dial func(ctx context.Context, address string) (net.Conn, error)
	// Listen opens the listener. Nil listens on loopback. It is for a test of
	// a proxy that cannot start or dies.
	Listen func() (net.Listener, error)
	// Guard is asked about every write call that can be decoded: the proxy is
	// then that of an apply. Nil is that of a plan, which asks about none.
	Guard Guard
	// Resolve returns the addresses of a host, to refuse those of this
	// machine. Nil asks the system.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Seen is what a proxy saw while it ran.
type Seen struct {
	// Reads are the objects that were asked about, sorted and once each.
	Reads []Read
	// Calls are the requests that were intercepted, and Tunnels the
	// connections that were passed on unread. Unknown are the calls among
	// Calls that could not be decoded, and every tunnel is unknown too.
	Calls, Unknown, Tunnels int
	// Writes are the write calls that were intercepted, and UnknownWrites
	// those among them of which nobody can tell what they write: they are sent
	// on and never refused. Both are counted with a Guard only.
	Writes, UnknownWrites int
	// Wrote counts the write calls by their service.
	Wrote map[string]int
	// Services counts the intercepted calls by their service, as "S3".
	Services map[string]int
	// Over says that more than MaxReads objects were read, so that Reads does
	// not have them all. Named counts the objects that the calls named, a
	// repeated one each time.
	Over  bool
	Named int
	// Failures are the requests and tunnels that did not reach their server.
	Failures Failures
}

// Failures counts what did not reach its server, by why. Nothing of a host or
// a path is kept.
type Failures struct {
	// Dial, Certificate, Timeout, and Other are of intercepted calls, which
	// are calls to AWS. Tunnel is of connections that would have been passed
	// on unread.
	Dial, Certificate, Timeout, Other, Tunnel int
}

// AWS is the number of failures of calls to AWS.
func (f Failures) AWS() int { return f.Dial + f.Certificate + f.Timeout + f.Other }

// Proxy is one run of the proxy. Close ends it.
type Proxy struct {
	opt      Options
	url      string
	auth     string // the value of Proxy-Authorization that is let in
	ca       *x509.Certificate
	caKey    *ecdsa.PrivateKey // in memory only
	leafKey  *ecdsa.PrivateKey
	caPEM    []byte
	outer    *http.Server
	inner    *http.Server
	accepted chan net.Conn
	done     chan struct{}

	mu     sync.Mutex
	leaves map[string]*tls.Certificate
	open   map[net.Conn]bool
	reads  map[Read]bool
	seen   Seen
	closed bool
	died   error
}

// Start listens on a port of loopback that the system chooses.
func Start(opt Options) (*Proxy, error) {
	p := &Proxy{
		opt: opt, leaves: map[string]*tls.Certificate{}, open: map[net.Conn]bool{}, reads: map[Read]bool{},
		accepted: make(chan net.Conn), done: make(chan struct{}),
	}
	if err := p.makeCA(); err != nil {
		return nil, err
	}
	if p.opt.Transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DisableCompression = true // the answer goes on as it came
		t.ForceAttemptHTTP2 = false
		if opt.Guard == nil {
			// Never for an apply: a write that was sent and not yet answered
			// would be sent again.
			t.ResponseHeaderTimeout = answerDeadline
		}
		p.opt.Transport = t
	}
	var roots *x509.CertPool // nil: those of the system
	if len(opt.Bundle) > 0 {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(opt.Bundle) {
			return nil, errors.New("the bundle of certificates of the job (AWS_CA_BUNDLE) has no certificate in it")
		}
		if t, ok := p.opt.Transport.(*http.Transport); ok {
			t.TLSClientConfig = &tls.Config{RootCAs: roots}
		}
	}
	if p.opt.Dial == nil {
		p.opt.Dial = func(ctx context.Context, address string) (net.Conn, error) {
			return dialByEnvironment(ctx, roots, address)
		}
	}
	if p.opt.Resolve == nil {
		p.opt.Resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if p.opt.Listen == nil {
		p.opt.Listen = func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	}
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	// Loopback is open to every user of the machine: without the password,
	// nobody else can send calls through this job's proxy.
	password := hex.EncodeToString(secret)
	p.auth = "Basic " + base64.StdEncoding.EncodeToString([]byte("tfbraid:"+password))
	listener, err := p.opt.Listen()
	if err != nil {
		return nil, err
	}
	p.url = (&url.URL{Scheme: "http", User: url.UserPassword("tfbraid", password), Host: listener.Addr().String()}).String()
	// Nothing that net/http would log is for the log of the run: it can name
	// hosts and requests.
	silent := log.New(io.Discard, "", 0)
	p.outer = &http.Server{Handler: http.HandlerFunc(p.connect), ErrorLog: silent, ReadHeaderTimeout: time.Minute}
	p.inner = &http.Server{
		Handler: http.HandlerFunc(p.forward), ErrorLog: silent, ReadHeaderTimeout: time.Minute,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if t, ok := c.(*tls.Conn); ok {
				if to, ok := t.NetConn().(*toHost); ok {
					return context.WithValue(ctx, hostKey{}, to.host)
				}
			}
			return ctx
		},
	}
	go p.listen(listener)
	go p.serve(p.inner, &channelListener{p, listener.Addr()})
	return p, nil
}

// serve runs one of the servers, and keeps why it stopped if Close did not
// stop it.
func (p *Proxy) serve(s *http.Server, l net.Listener) {
	err := s.Serve(l)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed && p.died == nil {
		p.died = err
	}
}

// listen serves the outer connections. The listener of an apply that stops is
// opened again at the same address, which the engine has: calls that fail
// there would end the apply worse than it ends without the proxy.
func (p *Proxy) listen(l net.Listener) {
	address := l.Addr().String()
	for range 3 {
		p.serve(p.outer, l)
		p.mu.Lock()
		closed := p.closed
		p.mu.Unlock()
		if closed || p.opt.Guard == nil {
			return
		}
		var err error
		if l, err = net.Listen("tcp", address); err != nil {
			return
		}
		// It is back: the proxy did not stop.
		p.mu.Lock()
		p.died = nil
		p.mu.Unlock()
	}
	l.Close()
}

// Err returns why the proxy stopped serving although it was not closed, or nil.
func (p *Proxy) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.died
}

// URL is what an engine is given as HTTPS_PROXY. It holds the password.
func (p *Proxy) URL() string { return p.url }

// Certificate is the certificate of the run's authority, in PEM. It is public:
// the key is nowhere but in this process.
func (p *Proxy) Certificate() []byte { return slices.Clone(p.caPEM) }

// Seen returns what the proxy has seen so far.
func (p *Proxy) Seen() Seen {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.seen
	out.Services, out.Wrote = maps.Clone(p.seen.Services), maps.Clone(p.seen.Wrote)
	for r := range p.reads {
		out.Reads = append(out.Reads, r)
	}
	slices.SortFunc(out.Reads, compareReads)
	return out
}

// Close ends the proxy and every connection through it.
func (p *Proxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	open := p.open
	p.open = map[net.Conn]bool{}
	p.mu.Unlock()
	close(p.done)
	p.outer.Close()
	p.inner.Close()
	for c := range open {
		c.Close()
	}
}

// track keeps a connection to close with the proxy, which a server does not do
// for one that was taken over.
func (p *Proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		c.Close()
		return false
	}
	p.open[c] = true
	return true
}

// drop closes a connection and forgets it.
func (p *Proxy) drop(c net.Conn) error {
	p.mu.Lock()
	delete(p.open, c)
	p.mu.Unlock()
	return c.Close()
}

func (p *Proxy) lifetime() time.Duration {
	if p.opt.Guard != nil {
		return applyLifetime
	}
	return Lifetime
}

func (p *Proxy) makeCA() error {
	var err error
	if p.caKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		return err
	}
	if p.leafKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		return err
	}
	template := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "tfbraid proxy, one run"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(p.lifetime()),
		// Good for the names of AWS alone, whoever holds it.
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{".amazonaws.com", ".amazonaws.com.cn", ".api.aws"},
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &p.caKey.PublicKey, p.caKey)
	if err != nil {
		return err
	}
	if p.ca, err = x509.ParseCertificate(der); err != nil {
		return err
	}
	p.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		panic(err) // crypto/rand does not fail
	}
	return n
}

// leaf is the certificate with which the proxy answers for a host.
func (p *Proxy) leaf(host string) (*tls.Certificate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c := p.leaves[host]; c != nil {
		return c, nil
	}
	template := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "tfbraid proxy"}, DNSNames: []string{host},
		NotBefore: p.ca.NotBefore, NotAfter: p.ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.ca, &p.leafKey.PublicKey, p.caKey)
	if err != nil {
		return nil, err
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: p.leafKey}
	if len(p.leaves) >= maxLeaves {
		clear(p.leaves)
	}
	p.leaves[host] = c
	return c, nil
}

// connect answers the outer connection, on which a client asks for a tunnel.
func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(p.auth)) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="tfbraid"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if r.Method != http.MethodConnect {
		w.WriteHeader(http.StatusMethodNotAllowed) // only HTTPS_PROXY is set
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	host = normalHost(host)
	var server net.Conn
	// A host that is intercepted is a name of AWS, and is not looked up here:
	// the way on does that.
	intercept := port == "443" && serviceOf(host).name != ""
	if !intercept {
		if p.local(r.Context(), host) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), tunnelDeadline)
		server, err = p.opt.Dial(ctx, r.Host)
		cancel()
		if err != nil {
			p.mu.Lock()
			p.seen.Failures.Tunnel++
			p.mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
			return
		}
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		if server != nil {
			server.Close()
		}
		return
	}
	client.SetDeadline(time.Time{})
	if !p.track(client) {
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		p.drop(client)
		if server != nil {
			server.Close()
		}
		return
	}
	// What the client sent after its request, before the answer, is part of
	// what follows.
	from := io.Reader(client)
	if n := buffered.Reader.Buffered(); n > 0 {
		early, _ := buffered.Reader.Peek(n)
		from = io.MultiReader(bytes.NewReader(slices.Clone(early)), client)
	}
	if intercept {
		conn := tls.Server(&toHost{Conn: client, reader: from, host: host, p: p}, &tls.Config{
			NextProtos:     []string{"http/1.1"},
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.leaf(host) },
		})
		select {
		case p.accepted <- conn:
		case <-p.done:
			conn.Close()
		}
		return
	}
	p.mu.Lock()
	p.seen.Tunnels++
	p.mu.Unlock()
	if !p.track(server) {
		p.drop(client)
		return
	}
	go func() {
		defer p.drop(client)
		defer p.drop(server)
		both := make(chan struct{}, 2)
		go func() { io.Copy(server, from); closeWrite(server); both <- struct{}{} }()
		go func() { io.Copy(client, server); closeWrite(client); both <- struct{}{} }()
		<-both
		<-both
	}()
}

// local reports whether a host is this machine or its link: a tunnel to it
// would give whoever has the password a way to what listens there only for this
// machine. A name that cannot be resolved here is not local: it is dialled by
// the proxy of the job, or not at all.
func (p *Proxy) local(ctx context.Context, host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return localAddr(addr)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := p.opt.Resolve(ctx, host)
	return err == nil && slices.ContainsFunc(addrs, localAddr)
}

// localAddr reports whether an address is of this machine, of its link, or one
// where a cloud gives a machine its credentials.
func localAddr(a netip.Addr) bool {
	// IsUnspecified, unlike the others, does not look into an IPv4 address
	// that is written as one of IPv6.
	a = a.Unmap()
	if nat64.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	return a.IsLoopback() || a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || metadataOfEC2.Contains(a)
}

var (
	// nat64 are the addresses that stand for an address of IPv4 behind a
	// translator.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
	// metadataOfEC2 has the metadata of an instance and the credentials of a
	// pod over IPv6.
	metadataOfEC2 = netip.MustParsePrefix("fd00:ec2::/32")
)

func closeWrite(c net.Conn) {
	if half, ok := c.(interface{ CloseWrite() error }); ok {
		half.CloseWrite()
		return
	}
	c.Close()
}

// forward takes one intercepted request, notes what it asks about, and sends
// it on as it came: its signature covers the host, the path, and the headers.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	host, _ := r.Context().Value(hostKey{}).(string)
	if host == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// What is recorded is decoded by the host that the client asked to be
	// connected to, and the request goes on with the Host that it has. So the
	// two have to be one, or a call would read one object and be recorded as
	// another.
	if !sameHost(r.Host, host) || r.TLS != nil && r.TLS.ServerName != "" && normalHost(r.TLS.ServerName) != host {
		w.WriteHeader(http.StatusMisdirectedRequest)
		return
	}
	control := http.NewResponseController(w)
	until := time.Now().Add(formDeadline)
	control.SetReadDeadline(until)
	service := serviceOf(host).name
	reads, known := decode(host, r)
	var call Call
	var action string
	var write bool
	if p.opt.Guard != nil {
		call, action, write = decodeWrite(host, r)
	}
	// A deadline that has passed stays: what was not sent is not waited for
	// after the answer either.
	if time.Now().Before(until) {
		control.SetReadDeadline(time.Time{})
	}
	p.note(service, reads, known)
	if write {
		p.mu.Lock()
		p.seen.Writes++
		if p.seen.Wrote == nil {
			p.seen.Wrote = map[string]int{}
		}
		p.seen.Wrote[service]++
		if call.Unknown {
			p.seen.UnknownWrites++
		}
		p.mu.Unlock()
		if len(call.Targets) > 0 && p.opt.Guard.Write(r, call) {
			refuse(w, service)
			return
		}
	}
	(&httputil.ReverseProxy{
		Transport: counted{p}, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(to *httputil.ProxyRequest) {
			to.Out.URL.Scheme, to.Out.URL.Host = "https", host
			to.Out.URL.RawQuery = to.In.URL.RawQuery // Rewrite drops what it cannot parse
			to.Out.Host = to.In.Host
		},
		ModifyResponse: func(answer *http.Response) error {
			if write {
				noteCreated(p.opt.Guard, service, action, answer)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Not one that the client gave up.
			status := http.StatusBadGateway
			if r.Context().Err() == nil {
				status = p.failed(err)
			}
			if p.opt.Guard != nil && status != statusCertificate {
				// In an apply the client sees what it would see without the
				// proxy, a connection that broke, and decides by its own rules
				// whether the call can be sent again.
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
		},
	}).ServeHTTP(w, r)
}

func (p *Proxy) note(service string, reads []Read, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen.Services == nil {
		p.seen.Services = map[string]int{}
	}
	p.seen.Services[service]++
	p.seen.Calls++
	if !known {
		p.seen.Unknown++
	}
	for _, read := range reads {
		p.seen.Named++
		switch {
		case p.reads[read]:
		case len(p.reads) < MaxReads:
			p.reads[read] = true
		default:
			p.seen.Over = true
		}
	}
}

// statusCertificate answers for a server whose certificate failed.
const statusCertificate = 495

// failed counts why a call did not reach AWS, and returns the status that
// answers it. The SDK sends a call again after a 502, as it does after a
// network error without the proxy. It does not for a certificate that fails,
// and with the proxy between it must not either: a plan would go on for many
// minutes.
func (p *Proxy) failed(err error) (status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := &p.seen.Failures
	var certificate *tls.CertificateVerificationError
	var timeout net.Error
	var op *net.OpError
	switch {
	case errors.As(err, &certificate):
		f.Certificate++
		return statusCertificate
	case errors.As(err, &timeout) && timeout.Timeout():
		f.Timeout++
	case errors.As(err, &op) && (op.Op == "dial" || op.Op == "proxyconnect"):
		f.Dial++
	default:
		f.Other++
	}
	return http.StatusBadGateway
}

// sameHost reports whether the Host of a request names the host, with no port
// or that of HTTPS.
func sameHost(header, host string) bool {
	if name, port, err := net.SplitHostPort(header); err == nil {
		if port != "443" {
			return false
		}
		header = name
	}
	return normalHost(header) == host
}

// counted is the transport of the proxy, with what goes wrong in it counted: a
// panic, and an answer that breaks off.
type counted struct{ p *Proxy }

func (c counted) RoundTrip(r *http.Request) (answer *http.Response, err error) {
	defer func() {
		if recover() != nil { // what it panicked with is not kept
			answer, err = nil, errors.New("the transport of the proxy panicked")
		}
	}()
	answer, err = c.p.opt.Transport.RoundTrip(r)
	if err == nil && answer.StatusCode != http.StatusSwitchingProtocols {
		answer.Body = &body{ReadCloser: answer.Body, p: c.p, request: r}
	}
	return answer, err
}

type body struct {
	io.ReadCloser
	p       *Proxy
	request *http.Request
	told    bool
}

func (b *body) Read(into []byte) (int, error) {
	n, err := b.ReadCloser.Read(into)
	if err != nil && err != io.EOF && !b.told && b.request.Context().Err() == nil {
		b.told = true
		b.p.failed(err)
	}
	return n, err
}

type hostKey struct{}

// toHost is a connection that asked for a host, read from where its request
// ended.
type toHost struct {
	net.Conn
	reader io.Reader
	host   string
	p      *Proxy
}

func (c *toHost) Close() error { return c.p.drop(c.Conn) }

func (c *toHost) Read(b []byte) (int, error) { return c.reader.Read(b) }

// channelListener hands the intercepted connections to the inner server.
type channelListener struct {
	p    *Proxy
	addr net.Addr
}

func (l *channelListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.p.accepted:
		return c, nil
	case <-l.p.done:
		return nil, net.ErrClosed
	}
}

func (l *channelListener) Close() error   { return nil }
func (l *channelListener) Addr() net.Addr { return l.addr }

// dialByEnvironment dials an address, through the proxy that the job has for
// HTTPS if it has one.
func dialByEnvironment(ctx context.Context, roots *x509.CertPool, address string) (net.Conn, error) {
	via, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: address}})
	if err != nil {
		return nil, err
	}
	return dialVia(ctx, via, roots, address)
}

func dialVia(ctx context.Context, via *url.URL, roots *x509.CertPool, address string) (net.Conn, error) {
	var d net.Dialer
	if via == nil {
		// The address that is dialled, and not only what the name resolved to
		// a moment ago.
		d.Control = func(_, address string, _ syscall.RawConn) error {
			at, err := netip.ParseAddrPort(address)
			if err == nil && localAddr(at.Addr()) {
				return errors.New("an address of this machine or its link")
			}
			return nil
		}
		return d.DialContext(ctx, "tcp", address)
	}
	if via.Scheme != "http" && via.Scheme != "https" {
		return nil, errors.New("the proxy of the job for HTTPS is neither http nor https")
	}
	at := via.Host
	if via.Port() == "" {
		at = net.JoinHostPort(via.Hostname(), map[string]string{"http": "80", "https": "443"}[via.Scheme])
	}
	conn, err := d.DialContext(ctx, "tcp", at)
	if err != nil {
		return nil, err
	}
	if via.Scheme == "https" {
		conn = tls.Client(conn, &tls.Config{ServerName: via.Hostname(), RootCAs: roots})
	}
	request := "CONNECT " + address + " HTTP/1.1\r\nHost: " + address + "\r\n"
	if via.User != nil {
		password, _ := via.User.Password()
		request += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(via.User.Username()+":"+password)) + "\r\n"
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		conn.Close()
		return nil, err
	}
	// The answer is read a byte at a time: what follows it is the server's.
	var answer []byte
	for !bytes.HasSuffix(answer, []byte("\r\n\r\n")) {
		var b [1]byte
		if _, err := io.ReadFull(conn, b[:]); err != nil || len(answer) > 16<<10 {
			conn.Close()
			return nil, errors.New("the proxy of the job for HTTPS did not answer")
		}
		answer = append(answer, b[0])
	}
	if fields := bytes.Fields(answer); len(fields) < 2 || string(fields[1]) != "200" {
		conn.Close()
		return nil, errors.New("the proxy of the job for HTTPS refused the tunnel")
	}
	return conn, nil
}
