package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const name = "account1.blob.core.windows.net:443"

// A client that asks for the name reaches the server on this machine, with
// TLS from end to end, and the server sees the name.
func TestTheNameLeadsToTheServer(t *testing.T) {
	var host string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		io.WriteString(w, "here")
	}))
	defer s.Close()
	l, err := listen(name, s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	client := s.Client()
	tr := client.Transport.(*http.Transport)
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: l.Addr().String()})
	// The certificate of the test server is for another name.
	tr.TLSClientConfig.ServerName = "example.com"
	res, err := client.Get("https://account1.blob.core.windows.net/container")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); string(body) != "here" || host != "account1.blob.core.windows.net" {
		t.Errorf("the answer is %q and the server saw the host %q", body, host)
	}
}

// Nothing else gets a connection: no other name, no other port, and no
// request that is not CONNECT. The server is not asked.
func TestEverythingElseIsRefused(t *testing.T) {
	asked := 0
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked++ }))
	defer s.Close()
	l, err := listen(name, s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, request := range []string{
		"CONNECT management.azure.com:443 HTTP/1.1\r\nHost: management.azure.com:443\r\n\r\n",
		"CONNECT account1.blob.core.windows.net:80 HTTP/1.1\r\nHost: account1.blob.core.windows.net:80\r\n\r\n",
		"CONNECT account2.blob.core.windows.net:443 HTTP/1.1\r\nHost: account2.blob.core.windows.net:443\r\n\r\n",
		"GET http://account1.blob.core.windows.net:443/ HTTP/1.1\r\nHost: account1.blob.core.windows.net:443\r\n\r\n",
		fmt.Sprintf("GET http://%s/ HTTP/1.1\r\nHost: %[1]s\r\n\r\n", s.Listener.Addr()),
	} {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, request)
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("%q: %v", request, err)
		}
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%q was answered with %d", strings.SplitN(request, "\r\n", 2)[0], res.StatusCode)
		}
		c.Close()
	}
	if asked != 0 {
		t.Errorf("the server was asked %d times", asked)
	}
}

// The target is an address of this machine, or there is no proxy.
func TestTheTargetIsOnThisMachine(t *testing.T) {
	for _, target := range []string{"example.com:443", "192.0.2.1:443", "localhost:443", "10000"} {
		if l, err := listen(name, target); err == nil {
			l.Close()
			t.Errorf("%s was taken", target)
		}
	}
}
