package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func targets(call Call) (out []string) {
	for _, t := range call.Targets {
		s := t.Type + " " + t.ID + strings.Join(t.Values, ",")
		if t.Child {
			s += " child"
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func TestDecodeWrite(t *testing.T) {
	const iam, ec2 = "iam.amazonaws.com", "ec2.us-east-1.amazonaws.com"
	for _, c := range []struct {
		method, host, target, body string
		write                      bool
		want                       []string
	}{
		{"POST", iam, "/", "Action=CreateRole&RoleName=app", true, []string{"aws_iam_role app"}},
		{"POST", iam, "/", "Action=GetRole&RoleName=app", false, nil},
		{"POST", iam, "/", "Action=AttachRolePolicy&RoleName=app&PolicyArn=arn:aws:iam::1:policy/p", true, []string{
			"aws_iam_policy arn:aws:iam::1:policy/p child", "aws_iam_role app child", "aws_iam_role_policy_attachment app,arn:aws:iam::1:policy/p"}},
		{"POST", iam, "/", "Action=PutRolePolicy&RoleName=app&PolicyName=in&PolicyDocument=secret", true, []string{
			"aws_iam_role app child", "aws_iam_role_policy app,in", "aws_iam_role_policy app:in"}},
		{"POST", iam, "/", "Action=CreatePolicy&PolicyName=p", true, []string{"aws_iam_policy p"}},
		{"POST", iam, "/", "Action=UpdateAccountPasswordPolicy&MinimumPasswordLength=12", true, nil},
		{"POST", ec2, "/", "Action=AuthorizeSecurityGroupIngress&GroupId=sg-1", true, []string{"aws_security_group sg-1 child"}},
		{"POST", ec2, "/", "Action=DeleteSecurityGroup&GroupId=sg-1", true, []string{"aws_security_group sg-1"}},
		{"POST", ec2, "/", "Action=CreateTags&ResourceId.1=vpc-1&ResourceId.2=subnet-2&ResourceId.3=zzz-3", true, []string{"aws_subnet subnet-2", "aws_vpc vpc-1"}},
		{"POST", ec2, "/", "Action=CreateRoute&RouteTableId=rtb-1&DestinationCidrBlock=10.0.0.0/8", true, []string{"aws_route rtb-1,10.0.0.0/8", "aws_route_table rtb-1 child"}},
		{"POST", ec2, "/", "Action=RunInstances&SubnetId=subnet-1&SecurityGroupId.1=sg-1", true, []string{"aws_security_group sg-1 child", "aws_subnet subnet-1 child"}},
		{"PUT", "logs.s3.amazonaws.com", "/", "", true, []string{"aws_s3_bucket logs"}},
		{"DELETE", "logs.s3.amazonaws.com", "/?policy", "", true, []string{"aws_s3_bucket logs"}},
		{"PUT", "logs.s3.amazonaws.com", "/a/b", "", true, []string{"aws_s3_bucket logs child", "aws_s3_object logs,a/b"}},
		{"POST", "logs.s3.amazonaws.com", "/?delete", "<Delete/>", true, nil},
		{"GET", "logs.s3.amazonaws.com", "/a", "", false, nil},
		{"POST", "sts.amazonaws.com", "/", "Action=AssumeRole&RoleName=app", false, nil},
		{"POST", "lambda.us-east-1.amazonaws.com", "/x", "", false, nil},
	} {
		r := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
		if c.body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		call, _, write := decodeWrite(c.host, r)
		if got := targets(call); write != c.write || !slices.Equal(got, c.want) {
			t.Errorf("%s %s%s %s: write %t %q", c.method, c.host, c.target, c.body, write, got)
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != c.body {
			t.Errorf("%s: the body was not left: %q %v", c.target, body, err)
		}
	}
}

// guarding is a Guard that keeps what it is asked and told.
type guarding struct {
	mu      sync.Mutex
	refuses bool
	calls   []Call
	made    []string
}

func (g *guarding) Write(_ *http.Request, c Call) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, c)
	return g.refuses
}

func (g *guarding) Created(typ, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.made = append(g.made, typ+" "+id)
}

// A refused call is not sent on, and the SDK, which sends again after what can
// pass, sends it once.
func TestRefusedCallIsSentOnce(t *testing.T) {
	sent := 0
	g := &guarding{refuses: true}
	p := start(t, Options{Guard: g, Transport: stand(func(r *http.Request) (*http.Response, error) {
		sent++
		return answers(200)(r)
	})})
	c := s3.New(s3.Options{
		Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("AKIAIOSFODNN7EXAMPLE", "s", ""),
		HTTPClient: client(t, p.URL(), p.Certificate()), RetryMaxAttempts: 5,
	})
	_, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String("logs"), Key: aws.String("a"), Body: strings.NewReader("x")})
	var answer interface {
		ErrorCode() string
		ErrorMessage() string
	}
	if !errors.As(err, &answer) || answer.ErrorCode() != refusedCode || answer.ErrorMessage() != refusedText {
		t.Errorf("%v", err)
	}
	if len(g.calls) != 1 || sent != 0 || p.Seen().Writes != 1 {
		t.Errorf("asked %d times, sent on %d, seen %+v", len(g.calls), sent, p.Seen())
	}
}

// What cannot be decoded is sent on, counted, and never refused; so is every
// write where nobody guards.
func TestUnknownWriteIsSentOn(t *testing.T) {
	sent := 0
	g := &guarding{refuses: true}
	forward := stand(func(r *http.Request) (*http.Response, error) {
		sent++
		return answers(200)(r)
	})
	for i, guard := range []Guard{g, nil} {
		p := start(t, Options{Guard: guard, Transport: forward})
		answer, err := client(t, p.URL(), p.Certificate()).PostForm("https://iam.amazonaws.com/", url.Values{"Action": {"UpdateAccountPasswordPolicy"}})
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
		want := [2]int{1, 1}
		if i == 1 {
			want = [2]int{}
		}
		if seen := p.Seen(); answer.StatusCode != 200 || [2]int{seen.Writes, seen.UnknownWrites} != want {
			t.Errorf("status %d, %+v", answer.StatusCode, seen)
		}
	}
	if sent != 2 || len(g.calls) != 0 {
		t.Errorf("sent %d, asked %v", sent, g.calls)
	}
}

// The ID of what a call created is read from its answer, which arrives whole.
func TestCreatedIDs(t *testing.T) {
	const xml = `<CreateSecurityGroupResponse><groupId>sg-new</groupId><vpcId>vpc-old</vpcId></CreateSecurityGroupResponse>`
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	z.Write([]byte(xml))
	z.Close()
	for encoding, body := range map[string]string{"": xml, "gzip": zipped.String()} {
		g := &guarding{}
		p := start(t, Options{Guard: g, Transport: stand(func(r *http.Request) (*http.Response, error) {
			header := http.Header{}
			if encoding != "" {
				header.Set("Content-Encoding", encoding)
			}
			return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
		c := client(t, p.URL(), p.Certificate())
		c.Transport.(*http.Transport).DisableCompression = true
		answer, err := c.PostForm("https://ec2.us-east-1.amazonaws.com/", url.Values{"Action": {"CreateSecurityGroup"}, "VpcId": {"vpc-old"}})
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(answer.Body)
		answer.Body.Close()
		if !slices.Equal(g.made, []string{"aws_security_group sg-new"}) || string(got) != body {
			t.Errorf("%q: made %q, %d of %d bytes", encoding, g.made, len(got), len(body))
		}
	}
}

// In an apply a call that was sent is not cut off by a deadline of the proxy,
// and a connection to AWS that breaks breaks the client's, as without the proxy.
func TestProxyOfAnApplyCutsNothing(t *testing.T) {
	old := answerDeadline
	answerDeadline = 100 * time.Millisecond
	t.Cleanup(func() { answerDeadline = old })
	slow := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(600 * time.Millisecond) }))
	defer slow.Close()
	own := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: slow.Certificate().Raw})
	p := start(t, Options{Guard: &guarding{}, Bundle: own})
	transport := p.opt.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, slow.Listener.Addr().String())
	}
	answer, err := client(t, p.URL(), p.Certificate()).Get("https://iam.amazonaws.com/")
	if err != nil || answer.StatusCode != 200 {
		t.Fatalf("a slow answer: %v %+v", err, answer)
	}
	answer.Body.Close()
	block, _ := pem.Decode(p.Certificate())
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if good := time.Until(ca.NotAfter); good < 6*24*time.Hour || good > 8*24*time.Hour {
		t.Errorf("good for %s", good)
	}

	broken := start(t, Options{Guard: &guarding{}, Transport: stand(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "read", Err: errors.New("reset")}
	})})
	if answer, err := client(t, broken.URL(), broken.Certificate()).Get("https://iam.amazonaws.com/"); err == nil {
		answer.Body.Close()
		t.Errorf("an answer for a connection that broke: %s", answer.Status)
	}
	if broken.Seen().Failures.Other == 0 {
		t.Errorf("not counted: %+v", broken.Seen().Failures)
	}
}

type closingOnce struct {
	net.Listener
	once sync.Once
}

func (l *closingOnce) Accept() (c net.Conn, err error) {
	broke := false
	l.once.Do(func() { broke = true })
	if broke {
		l.Listener.Close()
		return nil, errors.New("the listener broke")
	}
	return l.Listener.Accept()
}

// The listener of an apply that stops is opened again at its address.
func TestListenerOfAnApplyIsOpenedAgain(t *testing.T) {
	p := start(t, Options{Guard: &guarding{}, Transport: answers(200), Listen: func() (net.Listener, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		return &closingOnce{Listener: l}, err
	}})
	c := client(t, p.URL(), p.Certificate())
	c.Transport.(*http.Transport).DisableKeepAlives = true
	var answer *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if answer, err = c.Get("https://iam.amazonaws.com/"); err == nil {
			answer.Body.Close()
			return
		}
	}
	t.Fatalf("not opened again: %v", err)
}
