package tx

import (
	"bytes"
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// An apply that is given no approval plans like a plan (13.2): the plan with
// refresh goes through the proxy, what it read is in the report, and nothing is
// reserved. The engine is wrapped, and stands for a provider that reads a role.
func TestApplyWithoutAnApprovalIsObserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	wrapper := filepath.Join(t.TempDir(), "engine")
	script := `#!/bin/sh
case "$*" in
"plan "*-refresh=true*) TFBRAID_TEST_PROVIDER=1 '` + os.Args[0] + `' -test.run='^TestReadAsAProvider$' -test.timeout=1m >&2 || exit 1 ;;
esac
exec '` + f.bin + `' "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	noDNS(t)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("AWS_CA_BUNDLE", "")
	withProxyOptions(t, proxy.Options{Transport: fine, Resolve: outside})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	before, err := os.ReadFile(filepath.Join(f.root, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	rep, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Coordinator: c, PRRef: "o/r#1", Observe: true, Log: &log},
		Actor:       registry.Actor{Kind: "agent", Name: "test"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if rep.Result != report.Blocked || rep.Transaction == nil || rep.Transaction.Status != "PLANNED" ||
		!slices.ContainsFunc(rep.Findings, func(f report.Finding) bool { return f.Code == "PLAN_CHANGED" }) {
		t.Fatalf("%+v\n%s", rep, log.String())
	}
	read := slices.ContainsFunc(rep.Footprint, func(k report.Key) bool {
		return k.Mode == "r" && strings.HasPrefix(k.Key, "real:aws/aws_iam_role/hmac:") && k.Reason == "read by the plan: IAM"
	})
	if !read || !strings.Contains(log.String(), "proxy: observe: 1 calls of the plan were seen") {
		t.Errorf("what was read is not in the report: %+v\n%s", rep.Footprint, log.String())
	}
	reg, _, err := c.Load(ctx)
	if err != nil || len(reg.Txs) != 0 || len(reg.Tickets) != 0 {
		t.Errorf("something was reserved: %+v, %v", reg, err)
	}
	if after, err := os.ReadFile(filepath.Join(f.root, stateFile)); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the state changed: %v", err)
	}
}

// TestReadAsAProvider is the provider of the engine above, in a process of its
// own: one call through the proxy that the engine was given, and no way without
// it.
func TestReadAsAProvider(t *testing.T) {
	if os.Getenv("TFBRAID_TEST_PROVIDER") == "" {
		t.Skip("run by TestApplyWithoutAnApprovalIsObserved")
	}
	at, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil || at.User == nil || at.User.Username() != "tfbraid" {
		t.Fatal("the engine was not given the proxy of tfbraid")
	}
	bundle, err := os.ReadFile(os.Getenv("AWS_CA_BUNDLE"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(bundle)
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: roots}}}
	get(t, c, "https://iam.amazonaws.com/?Action=GetRole&RoleName="+cmp.Or(os.Getenv("TFBRAID_TEST_ROLE"), "app"))
}
