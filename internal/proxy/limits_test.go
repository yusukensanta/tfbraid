package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func answers(status int) stand {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
}

func TestReadsAreBounded(t *testing.T) {
	p := start(t, Options{Transport: answers(200)})
	c := client(t, p.URL(), p.Certificate())
	const calls, each = 4, 1000
	for i := range calls {
		form := url.Values{"Action": {"DescribeInstances"}}
		for j := range each {
			form.Set("InstanceId."+strconv.Itoa(j+1), fmt.Sprintf("i-%d-%d", i, j))
		}
		answer, err := c.PostForm("https://ec2.us-east-1.amazonaws.com/", form)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
	}
	if seen := p.Seen(); !seen.Over || len(seen.Reads) != MaxReads || seen.Named != calls*each {
		t.Errorf("over %t, %d reads, %d named", seen.Over, len(seen.Reads), seen.Named)
	}
	// A name that no object has is not kept.
	r := httptest.NewRequest("GET", "/?Action=GetRole&RoleName="+strings.Repeat("x", maxID+1), nil)
	if reads, known := decode("iam.amazonaws.com", r); known || len(reads) != 0 {
		t.Errorf("kept a name of %d bytes", maxID+1)
	}
}

// The reviewer's case, run as a process of its own: a server whose authority
// the system trusts, and the bundle of the job does not, is refused.
func TestBundleReplacesTheSystemRoots(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SSL_CERT_FILE names the roots of the system on Linux")
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	certificate := server.Certificate()
	if address := os.Getenv("PROXY_TEST_SERVER"); address != "" {
		raw, err := os.ReadFile(os.Getenv("PROXY_TEST_BUNDLE"))
		if err != nil {
			t.Fatal(err)
		}
		for want, bundle := range map[int][]byte{http.StatusOK: nil, statusCertificate: raw} {
			p := start(t, Options{Bundle: bundle})
			transport := p.opt.Transport.(*http.Transport)
			transport.Proxy = nil
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, address)
			}
			if transport.TLSClientConfig == nil {
				transport.TLSClientConfig = &tls.Config{}
			}
			transport.TLSClientConfig.ServerName = "example.com"
			answer, err := client(t, p.URL(), p.Certificate()).Get("https://iam.amazonaws.com/")
			if err != nil {
				t.Fatal(err)
			}
			answer.Body.Close()
			if answer.StatusCode != want {
				t.Errorf("with a bundle %t: status %d, want %d", bundle != nil, answer.StatusCode, want)
			}
		}
		return
	}
	dir := t.TempDir()
	// The certificate of the server is what the system trusts, and the bundle
	// has another one.
	system, bundle := dir+"/system.pem", dir+"/bundle.pem"
	if err := os.WriteFile(system, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, start(t, Options{}).Certificate(), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBundleReplacesTheSystemRoots$", "-test.v", "-test.timeout=1m")
	child.Env = append(os.Environ(), "SSL_CERT_FILE="+system, "SSL_CERT_DIR="+dir+"/none",
		"PROXY_TEST_SERVER="+server.Listener.Addr().String(), "PROXY_TEST_BUNDLE="+bundle)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A request is recorded by the host that the client asked to be connected to,
// so it may name no other one.
func TestHostOtherThanTheConnectedOne(t *testing.T) {
	var sent []string
	p := start(t, Options{Transport: stand(func(r *http.Request) (*http.Response, error) {
		sent = append(sent, r.Host)
		return answers(200)(r)
	})})
	const connected = "s3.us-east-1.amazonaws.com"
	for _, c := range []struct {
		host, sni string
		status    int
	}{
		{"", "", 200},
		{connected + ":443", "", 200},
		{strings.ToUpper(connected) + ".", "", 200},
		{"victim-bucket." + connected, "", 421},
		{connected + ":8443", "", 421},
		{"", "victim-bucket." + connected, 421},
	} {
		h := client(t, p.URL(), p.Certificate())
		if c.sni != "" { // the certificate is for the connected host alone
			h.Transport.(*http.Transport).TLSClientConfig = &tls.Config{ServerName: c.sni, InsecureSkipVerify: true}
		}
		r, err := http.NewRequest("GET", "https://"+connected+"/decoy", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = c.host
		answer, err := h.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		if answer.StatusCode != c.status {
			t.Errorf("Host %q, SNI %q: status %d", c.host, c.sni, answer.StatusCode)
		}
	}
	if seen := p.Seen(); len(sent) != 3 || seen.Calls != 3 {
		t.Errorf("sent on %q, seen %+v", sent, seen)
	}
}

func TestOnlyWholeFormsAreIntercepted(t *testing.T) {
	for host, want := range map[string]string{
		"iam.corp.s3.amazonaws.com":                     "S3 iam.corp",
		"ec2.logs.s3.us-east-1.amazonaws.com":           "S3 ec2.logs",
		"s3.amazonaws.com":                              "S3",
		"logs.s3.amazonaws.com":                         "S3 logs",
		"my.dotted.logs.s3.eu-west-1.amazonaws.com":     "S3 my.dotted.logs",
		"logs.s3-us-west-2.amazonaws.com":               "S3 logs",
		"logs.s3.dualstack.us-east-1.amazonaws.com":     "S3 logs",
		"logs.s3-fips.dualstack.us-east-1.api.aws":      "S3 logs",
		"s3.dualstack.us-east-1.api.aws":                "S3",
		"logs.s3-accelerate.amazonaws.com":              "S3 logs",
		"logs.s3.cn-north-1.amazonaws.com.cn":           "S3 logs",
		"s3.us-gov-west-1.amazonaws.com":                "S3",
		"iam.amazonaws.com":                             "IAM",
		"iam.cn-north-1.amazonaws.com.cn":               "IAM",
		"iam.us-gov.amazonaws.com":                      "IAM",
		"iam.global.api.aws":                            "IAM",
		"iam-fips.amazonaws.com":                        "IAM",
		"sts.amazonaws.com":                             "STS",
		"sts-fips.us-gov-east-1.amazonaws.com":          "STS",
		"ec2.us-east-1.amazonaws.com":                   "EC2",
		"ec2-fips.dualstack.us-east-1.api.aws":          "EC2",
		"ec2.us-east-1.api.aws":                         "EC2",
		"evil-amazonaws.com":                            "",
		"s3.amazonaws.com.attacker.tld":                 "",
		"iam.example.amazonaws.com":                     "",
		"ec2-1-2-3-4.compute-1.amazonaws.com":           "",
		"db.abc.us-east-1.rds.amazonaws.com":            "",
		"ec2.us-east-1.elb.amazonaws.com":               "",
		"logs.s3-website-us-east-1.amazonaws.com":       "",
		"logs.s3-website.us-east-1.amazonaws.com":       "",
		"123.s3-control.us-east-1.amazonaws.com":        "",
		"a-123.s3-accesspoint.us-east-1.amazonaws.com":  "",
		"logs.vpce-0a1.s3.us-east-1.vpce.amazonaws.com": "",
		"vpce-0a1.ec2.us-east-1.vpce.amazonaws.com":     "",
		"lambda.us-east-1.amazonaws.com":                "",
		"x.mrap.accesspoint.s3-global.amazonaws.com":    "",
		"s3.global.amazonaws.com":                       "",
		"logs.s3.us-gov.amazonaws.com":                  "",
		"ec2.global.amazonaws.com":                      "",
		"sts.global.api.aws":                            "STS",
	} {
		s := serviceOf(normalHost(host))
		if got := strings.TrimSpace(s.name + " " + s.bucket); got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
	if s := serviceOf(normalHost("Logs.S3.US-East-1.AmazonAWS.com.")); s.name != "S3" || s.bucket != "logs" {
		t.Errorf("upper case and a trailing dot: %+v", s)
	}
}

func TestFailuresAreCounted(t *testing.T) {
	for want, fail := range map[Failures]error{
		{Dial: 1}:        &net.OpError{Op: "dial", Err: errors.New("refused")},
		{Certificate: 1}: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
		{Timeout: 1}:     &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded},
		{Other: 1}:       io.ErrUnexpectedEOF,
	} {
		p := start(t, Options{Transport: stand(func(*http.Request) (*http.Response, error) { return nil, fail })})
		answer, err := client(t, p.URL(), p.Certificate()).Get("https://iam.amazonaws.com/")
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		status := http.StatusBadGateway
		if want.Certificate > 0 {
			status = statusCertificate
		}
		if got := p.Seen().Failures; got != want || answer.StatusCode != status {
			t.Errorf("%v: %+v, status %d", fail, got, answer.StatusCode)
		}
	}
	p := start(t, Options{Resolve: outside, Dial: func(context.Context, string) (net.Conn, error) { return nil, errors.New("no") }})
	if _, err := client(t, p.URL(), p.Certificate()).Get("https://example.com/"); err == nil {
		t.Fatal("a tunnel that did not open")
	}
	if got := p.Seen().Failures; got != (Failures{Tunnel: 1}) || got.AWS() != 0 {
		t.Errorf("a tunnel: %+v", got)
	}
}

func TestAuthorityIsForAWSAloneAndShort(t *testing.T) {
	p := start(t, Options{})
	block, _ := pem.Decode(p.Certificate())
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, []string{".amazonaws.com", ".amazonaws.com.cn", ".api.aws"}) {
		t.Errorf("constraints: %t %v", ca.PermittedDNSDomainsCritical, ca.PermittedDNSDomains)
	}
	// Said here in numbers: a test that compares with the constant holds
	// whatever the constant says.
	if good := time.Until(ca.NotAfter); good > 12*time.Hour+time.Minute || good < 11*time.Hour {
		t.Errorf("good for %s", good)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for host, ok := range map[string]bool{"iam.amazonaws.com": true, "bank.example.com": false} {
		leaf, err := p.leaf(host)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(leaf.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: host}); (err == nil) != ok {
			t.Errorf("%s: %v", host, err)
		}
	}
}

func TestNothingIsKeptForEver(t *testing.T) {
	p := start(t, Options{Transport: answers(200)})
	for i := range maxLeaves + 10 {
		if _, err := p.leaf(fmt.Sprintf("b%d.s3.amazonaws.com", i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.leaves) > maxLeaves {
		t.Errorf("%d certificates are kept", len(p.leaves))
	}
	c := client(t, p.URL(), p.Certificate())
	answer, err := c.Get("https://iam.amazonaws.com/")
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	c.Transport.(*http.Transport).CloseIdleConnections()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		p.mu.Lock()
		open := len(p.open)
		p.mu.Unlock()
		if open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d closed connections are kept", open)
		}
	}
}

// connect asks the proxy for a tunnel and returns the status of the answer.
func connect(t *testing.T, p *Proxy, to string) int {
	t.Helper()
	at, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", at.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", to, to, p.auth)
	answer, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode
}

func TestNoTunnelToThisMachine(t *testing.T) {
	var dialled []string
	p := start(t, Options{
		Dial: func(_ context.Context, address string) (net.Conn, error) {
			dialled = append(dialled, address)
			return nil, errors.New("no")
		},
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "inside.example.com":
				return []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("127.0.0.2")}, nil
			case "metadata.example.com":
				return []netip.Addr{netip.MustParseAddr("::ffff:169.254.169.254")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
		},
	})
	for _, to := range []string{"[::ffff:0.0.0.0]:443", "[::ffff:127.0.0.1]:443", "[fd00:ec2::254]:80", "[fd00:ec2::23]:80",
		"[64:ff9b::a9fe:a9fe]:80", "[64:ff9b::7f00:1]:443", "127.0.0.1:443", "[::1]:22", "169.254.169.254:80", "[fe80::1]:443", "0.0.0.0:443", "inside.example.com:443", "metadata.example.com:80"} {
		if status := connect(t, p, to); status != http.StatusForbidden {
			t.Errorf("%s: status %d", to, status)
		}
	}
	// A private address, as of an endpoint in a network of the job, is none.
	if status := connect(t, p, "private.example.com:8443"); status != http.StatusBadGateway || !slices.Equal(dialled, []string{"private.example.com:8443"}) {
		t.Errorf("status %d, dialled %q", status, dialled)
	}
	// The address that is dialled counts, whatever a name resolved to before;
	// a proxy of the job on this machine is let through.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer server.Close()
	if c, err := dialVia(t.Context(), nil, nil, server.Listener.Addr().String()); err == nil {
		c.Close()
		t.Error("this machine was dialled")
	}
	via, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := dialVia(t.Context(), via, nil, "example.com:443")
	if err != nil {
		t.Fatalf("through the proxy of the job: %v", err)
	}
	c.Close()
}

// A client that does not send the body it announced does not hold a call for
// ever.
func TestFormBodyHasADeadline(t *testing.T) {
	old := formDeadline
	formDeadline = 200 * time.Millisecond
	t.Cleanup(func() { formDeadline = old })
	p := start(t, Options{Transport: stand(func(r *http.Request) (*http.Response, error) {
		if _, err := io.ReadAll(r.Body); err != nil {
			return nil, err
		}
		return answers(200)(r)
	})})
	body, stall := io.Pipe()
	defer stall.Close()
	r, err := http.NewRequest("POST", "https://iam.amazonaws.com/", body)
	if err != nil {
		t.Fatal(err)
	}
	r.ContentLength = 100
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	go stall.Write([]byte("Action="))
	h := client(t, p.URL(), p.Certificate())
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		if answer, err := h.Do(r); err == nil {
			answer.Body.Close()
		}
	}()
	select {
	case <-answered:
	case <-time.After(3 * time.Second):
		stall.CloseWithError(io.ErrUnexpectedEOF) // lets the call end
		t.Error("the call waited for the body")
		<-answered
	}
}

// A host that is intercepted is not looked up: the way on does that.
func TestNoLookupForAnInterceptedHost(t *testing.T) {
	var asked []string
	p := start(t, Options{Transport: answers(200), Resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
		asked = append(asked, host)
		return outside(ctx, host)
	}})
	for _, to := range []string{"iam.amazonaws.com:443", "logs.s3.amazonaws.com:443"} {
		if status := connect(t, p, to); status != http.StatusOK {
			t.Errorf("%s: status %d", to, status)
		}
	}
	if len(asked) != 0 {
		t.Errorf("looked up %q", asked)
	}
}

func TestTwoActions(t *testing.T) {
	for _, c := range []struct {
		target, body string
		known        bool
	}{
		{"/?Action=ListRoles", "Action=GetRole&RoleName=app", false},
		{"/?Action=GetRole", "Action=DeleteRole&RoleName=app", false},
		{"/?Action=GetRole", "Action=GetRole&RoleName=app", true},
		{"/", "Action=GetRole&RoleName=app&Action=GetRole", true},
	} {
		r := httptest.NewRequest("POST", c.target, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if reads, known := decode("iam.amazonaws.com", r); known != c.known || (len(reads) > 0) != c.known {
			t.Errorf("%s with %s: %v, %t", c.target, c.body, reads, known)
		}
	}
}

type breaking struct{ io.Reader }

func (breaking) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A transport that panics, and an answer that breaks off, are failures too.
func TestPanicAndBrokenAnswerAreCounted(t *testing.T) {
	for name, transport := range map[string]stand{
		"a panic": func(*http.Request) (*http.Response, error) { panic("header-secret") },
		"a broken answer": func(r *http.Request) (*http.Response, error) {
			answer, _ := answers(200)(r)
			answer.Body = io.NopCloser(breaking{})
			return answer, nil
		},
	} {
		p := start(t, Options{Transport: transport})
		if answer, err := client(t, p.URL(), p.Certificate()).Get("https://iam.amazonaws.com/"); err == nil {
			io.Copy(io.Discard, answer.Body)
			answer.Body.Close()
		}
		if got := p.Seen().Failures; got != (Failures{Other: 1}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// A tunnel that does not open, and a server that does not begin its answer, are
// not waited for for ever.
func TestWaitsOfTheProxyAreBounded(t *testing.T) {
	oldTunnel, oldAnswer := tunnelDeadline, answerDeadline
	tunnelDeadline, answerDeadline = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { tunnelDeadline, answerDeadline = oldTunnel, oldAnswer })
	p := start(t, Options{Resolve: outside, Dial: func(ctx context.Context, _ string) (net.Conn, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Second):
			return nil, errors.New("the dial had no end")
		}
	}})
	start := time.Now()
	if status := connect(t, p, "example.com:443"); status != http.StatusBadGateway || time.Since(start) > 5*time.Second {
		t.Errorf("a tunnel: status %d after %s", status, time.Since(start))
	}
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	q := proxyTo(t, server)
	c := client(t, q.URL(), q.Certificate())
	c.Timeout = 10 * time.Second
	answer, err := c.Get("https://iam.amazonaws.com/")
	if err != nil {
		t.Fatalf("a server that does not answer: %v", err)
	}
	answer.Body.Close()
	if answer.StatusCode != http.StatusBadGateway || q.Seen().Failures.Timeout != 1 {
		t.Errorf("status %d, %+v", answer.StatusCode, q.Seen().Failures)
	}
}

// proxyTo is a proxy whose own transport, bounds and all, leads to a server.
func proxyTo(t *testing.T, server *httptest.Server) *Proxy {
	t.Helper()
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	p := start(t, Options{Bundle: own})
	transport := p.opt.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, server.Listener.Addr().String())
	}
	return p
}
