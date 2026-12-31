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
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"time"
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
}

// Seen is what a proxy saw while it ran.
type Seen struct {
	// Reads are the objects that were asked about, sorted and once each.
	Reads []Read
	// Calls are the requests that were intercepted, and Tunnels the
	// connections that were passed on unread. Unknown are the calls among
	// Calls that could not be decoded, and every tunnel is unknown too.
	Calls, Unknown, Tunnels int
}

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
	go p.serve(p.outer, listener)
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
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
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
	intercept := port == "443" && serviceOf(host).name != ""
	if !intercept {
		if server, err = p.opt.Dial(r.Context(), r.Host); err != nil {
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
		client.Close()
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
		conn := tls.Server(&toHost{Conn: client, reader: from, host: host}, &tls.Config{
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
		client.Close()
		return
	}
	go func() {
		defer client.Close()
		defer server.Close()
		both := make(chan struct{}, 2)
		go func() { io.Copy(server, from); closeWrite(server); both <- struct{}{} }()
		go func() { io.Copy(client, server); closeWrite(client); both <- struct{}{} }()
		<-both
		<-both
		p.mu.Lock()
		delete(p.open, client)
		delete(p.open, server)
		p.mu.Unlock()
	}()
}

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
	reads, known := decode(host, r)
	p.mu.Lock()
	p.seen.Calls++
	if !known {
		p.seen.Unknown++
	}
	for _, read := range reads {
		p.reads[read] = true
	}
	p.mu.Unlock()
	(&httputil.ReverseProxy{
		Transport: p.opt.Transport, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		Rewrite: func(to *httputil.ProxyRequest) {
			to.Out.URL.Scheme, to.Out.URL.Host = "https", host
			to.Out.URL.RawQuery = to.In.URL.RawQuery // Rewrite drops what it cannot parse
			to.Out.Host = to.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}).ServeHTTP(w, r)
}

type hostKey struct{}

// toHost is a connection that asked for a host, read from where its request
// ended.
type toHost struct {
	net.Conn
	reader io.Reader
	host   string
}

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
