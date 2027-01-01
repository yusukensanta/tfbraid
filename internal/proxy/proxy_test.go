package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type stand func(*http.Request) (*http.Response, error)

func (s stand) RoundTrip(r *http.Request) (*http.Response, error) { return s(r) }

// client is what an engine is: it goes through the proxy and trusts what
// roots has.
func client(t *testing.T, proxyURL string, roots []byte) *http.Client {
	t.Helper()
	at, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(roots)
	transport := &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: pool}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: time.Minute}
}

func start(t *testing.T, opt Options) *Proxy {
	t.Helper()
	p, err := Start(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestInterceptedCallsGoOnAsTheyCame(t *testing.T) {
	var got []string
	p := start(t, Options{Transport: stand(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.String()+" host="+r.Host+" auth="+r.Header.Get("Authorization")+" forwarded="+r.Header.Get("X-Forwarded-For")+" body="+string(body))
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("answer"))}, nil
	})})
	c := client(t, p.URL(), p.Certificate())

	// A secret in a header, one in the body of a call that is decoded, and one
	// in that of a call that is not.
	send := func(method, address, body string) {
		t.Helper()
		r, err := http.NewRequest(method, address, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 header-secret")
		r.Header.Set("X-Amz-Security-Token", "token-secret")
		if body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		}
		answer, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer answer.Body.Close()
		if text, _ := io.ReadAll(answer.Body); string(text) != "answer" {
			t.Errorf("%s %s: answer %q", method, address, text)
		}
	}
	send("POST", "https://iam.amazonaws.com/", "Action=GetRole&RoleName=app&Version=2010-05-08&Password=body-secret")
	send("POST", "https://iam.amazonaws.com/", "Action=CreateAccessKey&UserName=someone&Secret=body-secret")

	want := "POST https://iam.amazonaws.com/ host=iam.amazonaws.com auth=AWS4-HMAC-SHA256 header-secret forwarded= body=Action=GetRole&RoleName=app&Version=2010-05-08&Password=body-secret"
	if len(got) != 2 || got[0] != want {
		t.Errorf("sent on %q", got)
	}
	seen := p.Seen()
	if seen.Calls != 2 || seen.Unknown != 1 || !slices.Equal(seen.Reads, []Read{{Service: "IAM", Type: "aws_iam_role", ID: "app", Name: true}}) {
		t.Errorf("seen %+v", seen)
	}
	// Everything that the proxy gives out.
	if out := fmt.Sprintf("%+v %s", seen, p.Certificate()); strings.Contains(out, "secret") || strings.Contains(out, "someone") {
		t.Errorf("kept from a header or a body: %s", out)
	}
}

func TestOtherHostsAreNotIntercepted(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "own") }))
	defer server.Close()
	var asked []string
	p := start(t, Options{Resolve: outside, Dial: func(_ context.Context, address string) (net.Conn, error) {
		asked = append(asked, address)
		return net.Dial("tcp", server.Listener.Addr().String())
	}})
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	// A service of AWS that is not decoded, too. The client trusts the server
	// alone, so it sees that nobody is in between.
	for _, host := range []string{"example.com", "lambda.us-east-1.amazonaws.com"} {
		c := client(t, p.URL(), own)
		c.Transport.(*http.Transport).TLSClientConfig.ServerName = "example.com"
		answer, err := c.Get("https://" + host + "/")
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(answer.Body)
		answer.Body.Close()
		if string(text) != "own" {
			t.Errorf("%s: %q", host, text)
		}
	}
	if seen := p.Seen(); seen.Tunnels != 2 || seen.Calls != 0 || len(seen.Reads) != 0 {
		t.Errorf("seen %+v", seen)
	}
	if !slices.Equal(asked, []string{"example.com:443", "lambda.us-east-1.amazonaws.com:443"}) {
		t.Errorf("dialled %q", asked)
	}
}

func TestProxyIsForItsJobAlone(t *testing.T) {
	p := start(t, Options{Transport: stand(func(*http.Request) (*http.Response, error) {
		t.Error("a call without the password was sent on")
		return nil, io.EOF
	})})
	at, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	if ip := net.ParseIP(at.Hostname()); ip == nil || !ip.IsLoopback() {
		t.Errorf("listens on %s", at.Hostname())
	}
	for _, user := range []*url.Userinfo{nil, url.UserPassword("tfbraid", "guess")} {
		other := *at
		other.User = user
		if _, err := client(t, other.String(), p.Certificate()).Get("https://iam.amazonaws.com/"); err == nil {
			t.Errorf("user %v was let in", user)
		}
	}
	// A certificate and nothing else: the key is nowhere to be written.
	block, rest := pem.Decode(p.Certificate())
	if block == nil || block.Type != "CERTIFICATE" || len(rest) != 0 {
		t.Errorf("not one certificate: %s", p.Certificate())
	}
}

func TestDecode(t *testing.T) {
	read := func(service, typ, id string, name bool) Read {
		return Read{Service: service, Type: typ, ID: id, Name: name}
	}
	bucket := func(b string) Read { return read("S3", "aws_s3_bucket", b, true) }
	object := func(b, k string) Read { return Read{Service: "S3", Type: "aws_s3_object", Bucket: b, Key: k} }
	for _, c := range []struct {
		method, host, target, body string
		want                       []Read
		known                      bool
	}{
		{"POST", "iam.amazonaws.com", "/", "Action=GetRole&RoleName=app", []Read{read("IAM", "aws_iam_role", "app", true)}, true},
		{"POST", "iam.amazonaws.com", "/", "Action=GetPolicyVersion&PolicyArn=arn:aws:iam::1:policy/p&VersionId=v1", []Read{read("IAM", "aws_iam_policy", "arn:aws:iam::1:policy/p", false)}, true},
		{"POST", "iam.amazonaws.com", "/", "Action=GetRolePolicy&RoleName=app&PolicyName=in", []Read{read("IAM", "aws_iam_role", "app", true), read("IAM", "aws_iam_role_policy", "app:in", false)}, true},
		{"GET", "iam.amazonaws.com", "/?Action=ListAttachedRolePolicies&RoleName=app", "", []Read{read("IAM", "aws_iam_role", "app", true)}, true},
		{"POST", "iam.amazonaws.com", "/", "Action=ListRoles", nil, false},
		{"POST", "iam.amazonaws.com", "/", "Action=DeleteRole&RoleName=app", nil, false},
		{"POST", "sts.eu-west-1.amazonaws.com", "/", "Action=GetCallerIdentity", nil, true},
		{"POST", "sts.amazonaws.com", "/", "Action=AssumeRole&RoleName=app", nil, false},
		{"POST", "ec2.us-east-1.amazonaws.com", "/", "Action=DescribeVpcs&VpcId.1=vpc-1&VpcId.2=vpc-2", []Read{read("EC2", "aws_vpc", "vpc-1", false), read("EC2", "aws_vpc", "vpc-2", false)}, true},
		{"POST", "ec2.us-east-1.amazonaws.com", "/", "Action=DescribeSecurityGroupRules&Filter.1.Name=group-id&Filter.1.Value.1=sg-1", []Read{read("EC2", "aws_security_group", "sg-1", false)}, true},
		{"POST", "ec2.us-east-1.amazonaws.com", "/", "Action=DescribeSecurityGroupRules&SecurityGroupRuleId.1=sgr-1", []Read{read("EC2", "aws_vpc_security_group_egress_rule", "sgr-1", false), read("EC2", "aws_vpc_security_group_ingress_rule", "sgr-1", false)}, true},
		{"POST", "ec2.us-east-1.amazonaws.com", "/", "Action=DescribeVpcs&Filter.1.Name=tag:Name&Filter.1.Value.1=main", nil, false},
		{"HEAD", "logs.s3.us-east-1.amazonaws.com", "/", "", []Read{bucket("logs")}, true},
		{"GET", "my.logs.s3.amazonaws.com", "/a/b%20c?tagging", "", []Read{bucket("my.logs"), object("my.logs", "a/b c")}, true},
		{"GET", "s3.eu-west-1.amazonaws.com", "/logs/a", "", []Read{bucket("logs"), object("logs", "a")}, true},
		{"GET", "s3.amazonaws.com", "/", "", nil, false},
		{"PUT", "logs.s3.amazonaws.com", "/a", "", nil, false},
		{"GET", "123456789012.s3-control.us-east-1.amazonaws.com", "/v20180820/x", "", nil, false},
		{"POST", "dynamodb.us-east-1.amazonaws.com", "/", "", nil, false},
		{"GET", "logs.vpce-0a1.s3.us-east-1.vpce.amazonaws.com", "/a", "", nil, false},
		{"POST", "iam.amazonaws.com.example.com", "/", "Action=GetRole&RoleName=app", nil, false},
	} {
		r := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
		if c.body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		got, known := decode(c.host, r)
		if !slices.Equal(got, c.want) || known != c.known {
			t.Errorf("%s %s%s %s: %+v, %t", c.method, c.host, c.target, c.body, got, known)
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != c.body {
			t.Errorf("%s: the body was not left as it was: %q, %v", c.host, body, err)
		}
	}
}

func TestLongBodyGoesOnWhole(t *testing.T) {
	body := "Action=GetRole&RoleName=app&Long=" + strings.Repeat("x", maxForm)
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if reads, known := decode("iam.amazonaws.com", r); known || reads != nil {
		t.Errorf("decoded %v", reads)
	}
	if got, err := io.ReadAll(r.Body); err != nil || string(got) != body {
		t.Errorf("sent on %d of %d bytes, %v", len(got), len(body), err)
	}
}

// The server is verified with the certificates of the job: its own bundle, and
// then those alone, or else those of the system. A certificate that fails ends
// the call.
func TestServersAreVerified(t *testing.T) {
	reached := 0
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	other := start(t, Options{}).Certificate() // any certificate that is not the server's
	for _, c := range []struct {
		name   string
		bundle []byte
		status int
	}{{"those of the system", nil, statusCertificate}, {"a bundle without it", other, statusCertificate}, {"a bundle with it", own, http.StatusOK}} {
		p := start(t, Options{Bundle: c.bundle})
		transport := p.opt.Transport.(*http.Transport)
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, server.Listener.Addr().String())
		}
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		config := transport.TLSClientConfig
		if config.InsecureSkipVerify {
			t.Fatal("a server is not verified")
		}
		config.ServerName = "example.com" // the name in the certificate of httptest
		var want *x509.CertPool           // those of the system
		if c.bundle != nil {
			want = x509.NewCertPool()
			want.AppendCertsFromPEM(c.bundle)
		}
		if (want == nil) != (config.RootCAs == nil) || want != nil && !config.RootCAs.Equal(want) {
			t.Errorf("%s: the roots are not those of the job", c.name)
		}
		before := reached
		answer, err := client(t, p.URL(), p.Certificate()).Get("https://iam.amazonaws.com/")
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		if answer.StatusCode != c.status || (reached > before) != (c.status == http.StatusOK) {
			t.Errorf("%s: status %d, reached the server %t", c.name, answer.StatusCode, reached > before)
		}
	}
	if _, err := Start(Options{Bundle: []byte("no certificate")}); err == nil {
		t.Error("a bundle without a certificate was taken")
	}
}
