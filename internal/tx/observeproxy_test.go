package tx

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func withProxyOptions(t *testing.T, options proxy.Options) {
	t.Helper()
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	proxyOptions = func() proxy.Options { return options }
}

type deadListener struct{ net.Listener }

func (deadListener) Accept() (net.Conn, error) { return nil, errors.New("the listener broke") }

// A proxy that cannot start, or that stops while the plan is made, refuses the
// plan: it is not made without observation.
func TestPlanWithAProxyThatFails(t *testing.T) {
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	for want, listen := range map[string]func() (net.Listener, error){
		"could not be started": func() (net.Listener, error) { return nil, errors.New("no port") },
		"stopped during the plan": func() (net.Listener, error) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				t.Cleanup(func() { l.Close() })
			}
			return deadListener{l}, err
		},
	} {
		withProxyOptions(t, proxy.Options{Listen: listen})
		_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Observe: true})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %v", want, err)
		}
	}
}

// The password of the proxy is given to the engine of the plan with refresh and
// to no other command, and neither it nor a key is written anywhere.
func TestProxyPasswordStaysWithItsPlan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	record := filepath.Join(t.TempDir(), "record")
	wrapper := filepath.Join(t.TempDir(), "engine")
	// After the observed plan, the files of the private workspaces are
	// searched, but for what init fetched.
	script := `#!/bin/sh
echo "$* | HTTPS_PROXY=$HTTPS_PROXY https_proxy=$https_proxy NO_PROXY=$NO_PROXY no_proxy=$no_proxy" >> '` + record + `'
case "$HTTPS_PROXY" in http://tfbraid:*) ;; *) exec '` + f.bin + `' "$@" ;; esac
'` + f.bin + `' "$@"; status=$?
password=${HTTPS_PROXY#http://tfbraid:}; password=${password%%@*}
for a in "$@"; do case "$a" in -out=*) out=${a#-out=} ;; esac; done
tmp=$(dirname "$out")
grep -rl --exclude-dir=.terraform -e "$password" -e "PRIVATE KEY" "$tmp" | sed 's/^/FOUND /' >> '` + record + `'
echo "SEARCHED $(ls "$tmp/` + caFile + `")" >> '` + record + `'
exit $status
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_PROXY", ".amazonaws.com")
	logFile := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, logFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Coordinator: c, PRRef: "o/r#1", Observe: true, Log: &log})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var passwords []string
	observed, searched := 0, false
	for line := range strings.Lines(string(raw)) {
		refreshing := strings.HasPrefix(line, "plan ") && strings.Contains(line, "-refresh=true")
		m := regexp.MustCompile(`http://tfbraid:([0-9a-f]+)@`).FindStringSubmatch(line)
		switch {
		case strings.HasPrefix(line, "FOUND "):
			t.Errorf("the password or a key is in a file: %s", line)
		case strings.HasPrefix(line, "SEARCHED "):
			searched = strings.Contains(line, caFile)
		case refreshing != (m != nil):
			t.Errorf("the password is given to the wrong command: %s", line)
		case refreshing:
			observed, passwords = observed+1, append(passwords, m[1])
			if !strings.Contains(line, "NO_PROXY= no_proxy=\n") {
				t.Errorf("the engine of the plan can go around the proxy: %s", line)
			}
		}
	}
	if observed == 0 || !searched {
		t.Fatalf("no observed plan was seen:\n%s", raw)
	}
	doc, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	stored := [][]byte{doc, log.Bytes()}
	files, err := filepath.Glob(logFile + "*")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		stored = append(stored, content)
	}
	for _, content := range stored {
		if slices.ContainsFunc(passwords, func(p string) bool { return bytes.Contains(content, []byte(p)) }) {
			t.Error("the password of the proxy was stored or reported")
		}
	}
	if os.Getenv("HTTPS_PROXY") != "" && strings.Contains(os.Getenv("HTTPS_PROXY"), "tfbraid:") {
		t.Error("the environment of tfbraid has the proxy")
	}
}

// The log says how many calls could not be decoded and how many connections
// were passed on unread.
func TestObservationIsCounted(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	withProxyOptions(t, proxy.Options{
		Transport: toEmulator("unused.invalid"), // no call reaches it: see the status below
		Dial: func(context.Context, string) (net.Conn, error) {
			return net.Dial("tcp", server.Listener.Addr().String())
		},
	})
	t.Setenv("AWS_CA_BUNDLE", "")
	var log bytes.Buffer
	opt := PlanOptions{Dir: t.TempDir(), Log: &log}
	o, err := opt.observe(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer o.proxy.Close()
	at, err := url.Parse(o.proxy.URL())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(o.proxy.Certificate())
	roots.AddCert(server.Certificate())
	transport := &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	// A call that names no object, and a host that is not decoded.
	for _, address := range []string{"https://iam.amazonaws.com/?Action=ListRoles", "https://example.com/"} {
		answer, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
	}
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	found := discover.Result{}
	o.add(&found, policy, opt.logf)
	const want = "1 calls of the plan were seen, of which 1 could not be decoded, and 1 connections to other hosts were passed on unread"
	if !strings.Contains(log.String(), want) || len(found.Claims) != 0 {
		t.Errorf("%v\n%s", found.Claims, log.String())
	}
}
