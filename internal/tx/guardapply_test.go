package tx

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

const writtenRole = "guarded-role-canary"

// writingEngine stands for an engine whose provider writes a role while it
// applies, which its plan did not say.
func writingEngine(t *testing.T, bin string) string {
	t.Helper()
	return wrapped(t, `case "$*" in
"apply "*) TFBRAID_TEST_WRITER=1 '`+os.Args[0]+`' -test.run='^TestWriteAsAProvider$' -test.timeout=1m >&2 || exit 1 ;;
esac
exec '`+bin+`' "$@"`)
}

// TestWriteAsAProvider is the provider of the engine above, in a process of its
// own: one write through the proxy that the engine was given. It fails where
// the write is refused.
func TestWriteAsAProvider(t *testing.T) {
	if os.Getenv("TFBRAID_TEST_WRITER") == "" {
		t.Skip("run by the tests of an apply that is guarded")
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
	answer, err := c.PostForm("https://iam.amazonaws.com/", url.Values{
		"Action": {"UpdateRole"}, "RoleName": {writtenRole}, "Description": {"x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		t.Fatalf("refused: %s", answer.Status)
	}
}

// guardedFixture is a change of one terraform_data, applied by an engine that
// writes a role besides, with a stand-in for AWS that counts what it is sent.
func guardedFixture(t *testing.T) (f *applyFixture, opt ApplyOptions, sent *atomic.Int32) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	f = newApplyFixture(t)
	f.branch("change", base("a1", "b0", "d0", "e0"))
	noDNS(t)
	for _, name := range []string{"NO_PROXY", "no_proxy", "AWS_CA_BUNDLE"} {
		t.Setenv(name, "")
	}
	sent = &atomic.Int32{}
	withProxyOptions(t, proxy.Options{Resolve: outside, Transport: answering(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		return fine.RoundTrip(r)
	})})
	opt = f.options("change")
	opt.Engine = writingEngine(t, f.bin)
	return f, opt, sent
}

func TestApplyGuardsWhatItWrites(t *testing.T) {
	for _, c := range []struct {
		name          string
		enforce, held bool
		sent          int32
		status        registry.Status
		code          string
		blocking      bool
	}{
		{name: "observe claims what nobody holds", sent: 1, status: registry.Committed, code: "UNPREDICTED_CALL"},
		{name: "enforce claims what nobody holds", enforce: true, sent: 1, status: registry.Committed, code: "UNPREDICTED_CALL"},
		{name: "observe sends on what another holds", held: true, sent: 1, status: registry.Committed, code: "UNPREDICTED_CALL"},
		{name: "enforce refuses what another holds", enforce: true, held: true, status: registry.Partial, code: "REAL_RESOURCE", blocking: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			bounded := boundedTest(t)
			f, opt, sent := guardedFixture(t)
			other := ""
			if c.held {
				other = holds(t, f.c, true, roleClaims(t, writtenRole)...)
			}
			var said bytes.Buffer
			opt.Observe, opt.ObserveWrites, opt.Enforce, opt.Log = true, true, c.enforce, &said
			rep, err := Apply(bounded, opt)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.status(rep.Transaction.ID); got != c.status || sent.Load() != c.sent {
				t.Errorf("status %s, sent %d: %+v", got, sent.Load(), rep.Findings)
			}
			i := slices.IndexFunc(rep.Findings, func(f report.Finding) bool { return f.Code == c.code })
			if i < 0 {
				t.Fatalf("no %s: %+v", c.code, rep.Findings)
			}
			found := rep.Findings[i]
			if found.Blocking != c.blocking || len(found.Keys) == 0 || (c.held && (len(found.ConflictsWith) != 1 || found.ConflictsWith[0].Tx != other)) {
				t.Errorf("%+v", found)
			}
			doc, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			if !regexp.MustCompile(`write calls of the apply were seen.*, and \d+ connections to other hosts were passed on`).Match(said.Bytes()) {
				t.Errorf("the log of the apply: %s", said.String())
			}
			if strings.Contains(string(doc), writtenRole) {
				t.Errorf("the report has the name of the object: %s", doc)
			}
			reg, _, err := f.c.Load(bounded)
			if err != nil {
				t.Fatal(err)
			}
			tx, _ := reg.Find(rep.Transaction.ID)
			claimed := slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return strings.Contains(string(c.Key), writtenRole) })
			if claimed == c.held {
				t.Errorf("claimed %v: %+v", claimed, tx.Claims)
			}
		})
	}
}

// Without "proxy: observe-writes", an apply is as it was: the engine has the
// environment of the job, and nothing listens for it. With "observe" the one
// proxy is that of the plan.
func TestApplyWithoutProxyIsAsItWas(t *testing.T) {
	for value, observe := range map[string]bool{"off": false, "observe": true} {
		t.Run(value, func(t *testing.T) { applyAsItWas(t, observe) })
	}
}

func applyAsItWas(t *testing.T, observe bool) {
	t.Helper()
	bounded := boundedTest(t)
	f, opt, _ := guardedFixture(t)
	started := 0
	proxyOptions = func() proxy.Options {
		started++
		return proxy.Options{Resolve: outside, Transport: fine}
	}
	const job = "http://127.0.0.1:1"
	t.Setenv("HTTPS_PROXY", job)
	t.Setenv("https_proxy", job)
	seen := filepath.Join(t.TempDir(), "env")
	// Only what the proxy would set is written down: the rest of the
	// environment may hold secrets.
	opt.Engine = wrapped(t, `case "$*" in "apply "*) printf '%s|%s|%s' "$HTTPS_PROXY" "$https_proxy" "$AWS_CA_BUNDLE" > '`+seen+`' ;; esac
exec '`+f.bin+`' "$@"`)
	opt.Observe = observe
	plans := 0
	if observe {
		plans = 1
	}
	rep, err := Apply(bounded, opt)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := job + "|" + job + "|"; string(got) != want || started != plans {
		t.Errorf("the engine of the apply had %q, and %d proxies were started: %+v", got, started, rep.Findings)
	}
}

// An apply whose proxy cannot start writes nothing.
func TestApplyWithAProxyThatCannotStart(t *testing.T) {
	bounded := boundedTest(t)
	f, opt, sent := guardedFixture(t)
	starts := 0
	proxyOptions = func() proxy.Options {
		starts++
		if starts == 1 { // that of the plan
			return proxy.Options{Resolve: outside, Transport: fine}
		}
		return proxy.Options{Listen: func() (net.Listener, error) { return nil, errors.New("no port") }}
	}
	opt.Observe, opt.ObserveWrites = true, true
	before := f.state()
	rep, err := Apply(bounded, opt)
	if err == nil || !strings.Contains(err.Error(), "nothing was applied") {
		t.Fatalf("%v: %+v", err, rep.Findings)
	}
	if f.state() != before || sent.Load() != 0 {
		t.Error("something was applied")
	}
	reg, _, err := f.c.Load(bounded)
	if err != nil {
		t.Fatal(err)
	}
	for _, tx := range reg.Txs {
		if tx.Status.Holds() {
			t.Errorf("%s still holds its footprint: %s", tx.ID, tx.Status)
		}
	}
}

// A write is sent only after its claim is stored: whatever ends tfbraid between
// the two leaves a claim without a write, which is released like any other, and
// never a write without its claim.
func TestTheClaimIsStoredBeforeTheWriteIsSent(t *testing.T) {
	bounded := boundedTest(t)
	f, opt, sent := guardedFixture(t)
	opt.Observe, opt.ObserveWrites = true, true
	var at atomic.Int32
	crashPoint = func(point string) {
		if point != "guard:claimed" {
			return
		}
		at.Add(1)
		reg, _, err := f.c.Load(bounded)
		if err != nil {
			t.Error(err)
			return
		}
		claimed := slices.ContainsFunc(reg.Txs, func(tx registry.Tx) bool {
			return tx.Status == registry.Applying && slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool {
				return strings.Contains(string(c.Key), writtenRole)
			})
		})
		if !claimed || sent.Load() != 0 {
			t.Errorf("at the claim: stored %v, sent %d", claimed, sent.Load())
		}
	}
	t.Cleanup(func() { crashPoint = nil })
	if _, err := Apply(bounded, opt); err != nil {
		t.Fatal(err)
	}
	if at.Load() != 1 || sent.Load() != 1 {
		t.Errorf("claimed %d times, sent %d", at.Load(), sent.Load())
	}
}
