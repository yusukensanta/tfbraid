package tx

import (
	"bytes"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/trace"
	"github.com/yusukensanta/tfbraid/internal/trace/collector"
)

// Tracing and observation together (DESIGN.md 9 and 13.5): an observed plan is
// the span "plan" as any other, nothing of the proxy is in what is sent, the
// proxy is closed before the command ends and so before the export, and the
// engine behind it has the environment of the job with the proxy for HTTPS and
// its bundle alone changed.
func TestObservedPlanIsTraced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	dir := t.TempDir()
	// The plan with refresh records its environment, and reads a role as a
	// provider would; the other plans record theirs.
	wrapper := wrapped(t, `case "$*" in
"plan "*-refresh=true*) env > '`+dir+`/observed'
	TFBRAID_TEST_PROVIDER=1 TFBRAID_TEST_ROLE=trace-canary-role '`+os.Args[0]+`' -test.run='^TestReadAsAProvider$' -test.timeout=1m >&2 || exit 1 ;;
"plan "*) env > '`+dir+`/other' ;;
esac
exec '`+f.bin+`' "$@"`)
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); strings.HasPrefix(name, "OTEL_") {
			t.Setenv(name, "") // which puts it back
			os.Unsetenv(name)
		}
	}
	received, endpoint := collector.Start(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	noDNS(t)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("AWS_CA_BUNDLE", "")
	withProxyOptions(t, proxy.Options{Transport: fine, Resolve: outside})
	var log bytes.Buffer
	recorder := trace.New("plan", "test", func(format string, args ...any) { t.Logf(format, args...) })
	if recorder == nil {
		t.Fatal("tracing is off")
	}
	rep, err := Plan(trace.With(ctx, recorder), PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Observe: true, Log: &log})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	environment := func(file string) map[string]string {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for line := range strings.Lines(string(raw)) {
			name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			out[name] = value
		}
		return out
	}
	observed, other := environment("observed"), environment("other")
	at, err := url.Parse(observed["HTTPS_PROXY"])
	if err != nil || at.User == nil {
		t.Fatalf("the engine had no proxy: %q", observed["HTTPS_PROXY"])
	}
	// Closed when the command has returned, and the export is after that.
	if c, err := net.DialTimeout("tcp", at.Host, 5*time.Second); err == nil {
		c.Close()
		t.Error("the proxy still listens when the command has ended")
	}
	if len(received.Requests()) != 0 {
		t.Error("something was sent before the command ended")
	}
	password, _ := at.User.Password()
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "AWS_CA_BUNDLE", "PWD", "OLDPWD", "SHLVL", "_"} {
		delete(observed, name)
		delete(other, name)
	}
	if !maps.Equal(observed, other) || observed["OTEL_EXPORTER_OTLP_ENDPOINT"] != endpoint {
		// Names only: a value of the environment of a job can be a token.
		for name := range observed {
			if observed[name] != other[name] {
				t.Errorf("%s differs", name)
			}
		}
		t.Error("the engine behind the proxy has another environment")
	}

	recorder.Report(rep)
	recorder.Finish(0)
	sent := received.Text()
	var names []string
	for _, s := range received.Take() {
		names = append(names, s.Name)
	}
	if !slices.Contains(names, "plan") || !slices.Contains(names, "tfbraid plan") {
		t.Fatalf("spans %q", names)
	}
	var read []string
	for _, k := range rep.Footprint {
		if k.Mode == "r" && strings.HasPrefix(k.Key, "real:") {
			read = append(read, k.Key)
		}
	}
	if len(read) == 0 {
		t.Fatalf("nothing was observed: %+v\n%s", rep.Footprint, log.String())
	}
	for _, of := range append(read, "amazonaws", "trace-canary-role", "aws_iam_role", "proxy", password, at.Host, "calls of the plan") {
		if strings.Contains(strings.ToLower(sent), strings.ToLower(of)) {
			t.Errorf("what is sent has %q:\n%s", of, sent)
		}
	}
}
