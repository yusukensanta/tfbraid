package trace

// The one HTTP exchange of the export, written here and not left to the
// Transport of net/http. That reads a connection from the moment it is made,
// and writes to the log of the process, by itself, what a server says before
// it is asked or after it has answered; over HTTP/2 it logs more, and sends a
// request again that a server refused. Here nothing is read but the answer to
// a request that was written, nothing is logged, and nothing is sent twice or
// elsewhere. It is HTTP/1.1.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
)

// maxAnswer bounds what is read for one request, headers included, and
// maxBody what of it is looked at.
const (
	maxAnswer = 1 << 20
	maxBody   = 64 << 10
)

// link is a connection to the endpoint, or to the proxy in front of it.
type link struct {
	conn  net.Conn
	limit *io.LimitedReader
	in    *bufio.Reader
	// whole: a request is written with its whole URL, as a proxy takes it.
	whole bool
	// proxy is what a request says to that proxy about who sends it.
	proxy string
	stop  func() bool
}

func newLink(conn net.Conn) *link {
	limit := &io.LimitedReader{R: conn, N: maxAnswer}
	return &link{conn: conn, limit: limit, in: bufio.NewReader(limit)}
}

func (l *link) close() {
	l.stop()
	l.conn.Close()
}

// dial connects to the endpoint, through the proxy that the environment names
// for it. The connection ends with ctx. why is in words of tfbraid.
func (r *Recorder) dial(ctx context.Context, request *http.Request) (_ *link, why string) {
	proxy, err := http.ProxyFromEnvironment(request)
	if err != nil {
		return nil, "the proxy of the environment cannot be read"
	}
	if proxy != nil && proxy.Scheme != "http" && proxy.Scheme != "https" {
		return nil, "the proxy of the environment is no http or https proxy"
	}
	first := request.URL
	if proxy != nil {
		first = proxy
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address(first))
	if err != nil {
		return nil, broken(ctx, err)
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer func() {
		if why != "" {
			stop()
			raw.Close()
		}
	}()
	conn := net.Conn(raw)
	// secure is TLS to the server at u over conn.
	secure := func(u *url.URL) string {
		config := r.tls.Clone()
		config.ServerName, config.NextProtos = u.Hostname(), []string{"http/1.1"}
		over := tls.Client(conn, config)
		if err := over.HandshakeContext(ctx); err != nil {
			return broken(ctx, err)
		}
		conn = over
		return ""
	}
	authorization := ""
	if proxy != nil {
		if proxy.User != nil {
			password, _ := proxy.User.Password()
			authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte(proxy.User.Username()+":"+password))
		}
		if proxy.Scheme == "https" {
			if why := secure(proxy); why != "" {
				return nil, why
			}
		}
		if request.URL.Scheme == "https" {
			// A tunnel through the proxy.
			target := address(request.URL)
			connect := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
			if authorization != "" {
				connect.Header.Set("Proxy-Authorization", authorization)
			}
			if err := connect.Write(conn); err != nil {
				return nil, broken(ctx, err)
			}
			l := newLink(conn)
			// The body of this answer is the tunnel, and is not read.
			answer, err := http.ReadResponse(l.in, connect)
			if err != nil {
				return nil, broken(ctx, err)
			}
			if answer.StatusCode != http.StatusOK {
				return nil, fmt.Sprintf("the proxy answered HTTP %d", answer.StatusCode)
			}
			if l.in.Buffered() > 0 {
				return nil, "the proxy sent what was not asked for"
			}
		}
	}
	if request.URL.Scheme == "https" {
		if why := secure(request.URL); why != "" {
			return nil, why
		}
	}
	l := newLink(conn)
	l.stop = stop
	if proxy != nil && request.URL.Scheme == "http" {
		l.whole, l.proxy = true, authorization
	}
	return l, ""
}

func address(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// broken says why a connection failed.
func broken(ctx context.Context, err error) string {
	var verification *tls.CertificateVerificationError
	switch {
	case ctx.Err() != nil:
		return ended(ctx)
	case errors.As(err, &verification):
		return "the certificate of the endpoint is not trusted"
	}
	return "the endpoint could not be reached"
}

// exchange writes the request and reads its answer. again says that the
// connection can take another request.
func (l *link) exchange(ctx context.Context, request *http.Request) (status int, body []byte, again bool, why string) {
	l.limit.N = maxAnswer
	write := request.Write
	if l.whole {
		if l.proxy != "" {
			request.Header.Set("Proxy-Authorization", l.proxy)
		}
		write = request.WriteProxy
	}
	// A server can answer before it has taken all: its answer counts.
	written := write(l.conn)
	var answer *http.Response
	var err error
	for range 5 { // an answer can have others of the 1xx kind before it
		if answer, err = http.ReadResponse(l.in, request); err != nil || answer.StatusCode >= 200 {
			break
		}
	}
	switch {
	case (err != nil || answer.StatusCode < 200) && written != nil:
		return 0, nil, false, broken(ctx, written)
	case ctx.Err() != nil:
		return 0, nil, false, ended(ctx)
	case err != nil || answer.StatusCode < 200:
		return 0, nil, false, "the endpoint gave no answer that can be read"
	}
	body, err = io.ReadAll(io.LimitReader(answer.Body, maxBody))
	if err == nil && len(body) < maxBody {
		again = written == nil && !answer.Close && l.in.Buffered() == 0
	}
	if ctx.Err() != nil {
		return 0, nil, false, ended(ctx)
	}
	return answer.StatusCode, body, again, ""
}
