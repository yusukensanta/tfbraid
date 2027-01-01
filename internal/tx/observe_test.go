package tx

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// routeOut says why this machine could reach another one. No setting of an
// environment keeps an engine at home: a provider block with no_proxy or
// https_proxy goes wherever it says. So a test that runs the AWS provider runs
// only where there is no way out at all (e2e/observe.sh).
func routeOut(interfaces []net.Interface) error {
	for _, i := range interfaces {
		if i.Flags&net.FlagUp != 0 && i.Flags&net.FlagLoopback == 0 {
			return fmt.Errorf("the interface %s is up: a test with the AWS provider must not be able to reach AWS. Run it with e2e/observe.sh", i.Name)
		}
	}
	return nil
}

// dialLoopback dials an address of loopback, and nothing else.
func dialLoopback(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return nil, fmt.Errorf("the test dials loopback alone, not %q", address)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, address)
}

// toEmulator sends a call for AWS to the emulator, with its Host as it was.
func toEmulator(emulator string) http.RoundTripper {
	transport := &http.Transport{DialContext: dialLoopback} // and no proxy
	return answering(func(r *http.Request) (*http.Response, error) {
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host = "http", emulator
		return transport.RoundTrip(out)
	})
}

func TestTheGuardsOfTheEmulator(t *testing.T) {
	// The check of the interfaces is part of what lets the test run.
	old := interfacesOf
	defer func() { interfacesOf = old }()
	interfacesOf = func() ([]net.Interface, error) { return []net.Interface{{Name: "eth0", Flags: net.FlagUp}}, nil }
	if _, err := emulatorAddress("http://127.0.0.1:5000"); err == nil || !strings.Contains(err.Error(), "eth0") {
		t.Errorf("a machine with a way out was let in: %v", err)
	}
	interfacesOf = func() ([]net.Interface, error) { return nil, nil }
	if _, err := emulatorAddress("http://192.0.2.1:5000"); err == nil {
		t.Error("an emulator on another machine was taken")
	}
	up, loopback := net.FlagUp, net.FlagUp|net.FlagLoopback
	if err := routeOut([]net.Interface{{Name: "lo", Flags: loopback}, {Name: "eth0"}}); err != nil {
		t.Error(err)
	}
	if err := routeOut([]net.Interface{{Name: "lo", Flags: loopback}, {Name: "eth0", Flags: up}}); err == nil {
		t.Error("a machine with a way out was taken")
	}
	for _, address := range []string{"192.0.2.1:443", "sts.amazonaws.com:443"} {
		if c, err := dialLoopback(ctx, "tcp", address); err == nil || !strings.Contains(err.Error(), "loopback alone") {
			t.Error(address, c, err)
		}
	}
	r, err := http.NewRequest("GET", "https://sts.amazonaws.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := toEmulator("192.0.2.1:80").RoundTrip(r); err == nil || !strings.Contains(err.Error(), "loopback alone") {
		t.Errorf("the stand-in left the machine: %v", err)
	}
}

// interfacesOf lists the interfaces of the machine. A test of the guard puts
// its own here.
var interfacesOf = net.Interfaces

// emulatorAddress is the address of the emulator that a value of
// TFBRAID_TEST_MOTO names, or why the test must not run: the address is not of
// loopback, or this machine has a way out.
func emulatorAddress(value string) (string, error) {
	moto := strings.TrimPrefix(value, "http://")
	if host, _, err := net.SplitHostPort(moto); err != nil || !net.ParseIP(host).IsLoopback() {
		return "", fmt.Errorf("TFBRAID_TEST_MOTO must be an address of loopback, not %q", moto)
	}
	interfaces, err := interfacesOf()
	if err != nil {
		return "", err
	}
	return moto, routeOut(interfaces)
}

// noDNS fails the test if the resolver of the system is asked.
func noDNS(t *testing.T) {
	t.Helper()
	old := net.DefaultResolver
	var asked atomic.Int32
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		asked.Add(1)
		return nil, errors.New("a test asks the resolver of the system")
	}}
	t.Cleanup(func() {
		net.DefaultResolver = old
		if n := asked.Load(); n > 0 {
			t.Errorf("the test asked the resolver of the system %d times", n)
		}
	})
}

// outside is a Resolve for the tests: every name is somewhere else.
func outside(context.Context, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
}

// emulatedAWS makes moto, which TFBRAID_TEST_MOTO names, the whole of AWS for
// this test: for the engines that are not observed, through a proxy of the
// job that stands for the internet, and for the proxy of tfbraid. It refuses
// to run where anything else could be reached.
func emulatedAWS(t *testing.T) {
	t.Helper()
	if os.Getenv("TFBRAID_TEST_MOTO") == "" {
		t.Skip("TFBRAID_TEST_MOTO is not set")
	}
	moto, err := emulatorAddress(os.Getenv("TFBRAID_TEST_MOTO"))
	if err != nil {
		t.Fatal(err)
	}
	noDNS(t)
	nowhere := func(context.Context, string) (net.Conn, error) { return nil, errors.New("not part of the test") }
	stands := proxy.Options{Transport: toEmulator(moto), Dial: nowhere, Resolve: outside}
	internet, err := proxy.Start(stands)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(internet.Close)
	bundle := filepath.Join(t.TempDir(), "internet.pem")
	if err := os.WriteFile(bundle, internet.Certificate(), 0o600); err != nil {
		t.Fatal(err)
	}
	const dead = "http://127.0.0.1:1"
	for name, value := range map[string]string{
		"HTTPS_PROXY": internet.URL(), "https_proxy": internet.URL(), "AWS_CA_BUNDLE": bundle,
		"HTTP_PROXY": dead, "http_proxy": dead, "ALL_PROXY": dead, "all_proxy": dead, "NO_PROXY": "", "no_proxy": "",
		"AWS_ACCESS_KEY_ID": "AKIAIOSFODNN7EXAMPLE", "AWS_SECRET_ACCESS_KEY": "secret-canary-key", "AWS_SESSION_TOKEN": "session-canary-token",
		"AWS_REGION": "us-east-1", "AWS_CONFIG_FILE": os.DevNull, "AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_MAX_ATTEMPTS": "1",
	} {
		t.Setenv(name, value)
	}
	for _, name := range []string{"AWS_ENDPOINT_URL", "AWS_PROFILE"} {
		t.Setenv(name, "") // which puts back what was there
		os.Unsetenv(name)
	}
	old := proxyOptions
	proxyOptions = func() proxy.Options { return stands }
	t.Cleanup(func() { proxyOptions = old })
}

// inEmulator puts a bucket or an object into moto.
func inEmulator(t *testing.T, path string) {
	t.Helper()
	r, err := http.NewRequest("PUT", "http://s3.amazonaws.com"+path, strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(path, "/") == 1 {
		r.Body, r.ContentLength = nil, 0
	}
	// An unsigned request; moto takes it for the account of any key.
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=0")
	answer, err := toEmulator(strings.TrimPrefix(os.Getenv("TFBRAID_TEST_MOTO"), "http://")).RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		t.Fatalf("PUT %s: %s", path, answer.Status)
	}
}

// An object that a data source reads is in the read set, and the read conflicts
// with a reservation that writes the object, though the two share no address
// (DESIGN.md 13.5, layer 2). With the AWS provider against moto.
func TestObserveDataSourceRead(t *testing.T) {
	ctx := boundedTest(t)
	engineBinary(t)
	emulatedAWS(t)
	name := "tfbraid-observe-" + strings.ToLower(newID(time.Now()))
	role := func(description string) string {
		return `resource "aws_iam_role" "shared" {
  name        = "` + name + `"
  description = "` + description + `"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "ec2.amazonaws.com" } }]
  })
}
`
	}
	// An object for the reader to look up, made in the emulator itself.
	for _, path := range []string{"/" + name + "-hidden", "/" + name + "-hidden/dir/hidden-key"} {
		inEmulator(t, path)
	}
	f := newFixture(t, ".", "", map[string]string{
		"main.tf": `terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}
provider "aws" {}
`,
		"role.tf": role("before"),
		// A data source that the reader's change does not depend on. The plans
		// without refresh read it, and it must not widen the read set.
		"unrelated.tf": `resource "aws_iam_role" "other" {
  name               = "` + name + `-other"
  assume_role_policy = aws_iam_role.shared.assume_role_policy
}
data "aws_iam_role" "unrelated" { name = aws_iam_role.other.name }
`,
	})
	// Without the lock file of init in the commits, every change holds the whole
	// state.
	lock, err := os.ReadFile(filepath.Join(f.root, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{lockFile: string(lock)})
	// The fixture applied the role; the user that the reader creates is not there.
	f.branch("writer", map[string]string{"role.tf": role("after")})
	f.branch("reader", map[string]string{"reader.tf": `data "aws_iam_role" "lookup" { name = "` + name + `" }
resource "aws_iam_user" "reader" {
  name = "` + name + `"
  tags = { role = data.aws_iam_role.lookup.unique_id }
}
`})
	logFile := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, logFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	var log bytes.Buffer
	options := func(head string, observe bool) PlanOptions {
		return PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: c, PRRef: "o/r#" + head, Observe: observe, Log: &log}
	}
	written, err := Apply(ctx, ApplyOptions{
		PlanOptions: options("writer", true), AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"},
	})
	if err != nil || written.Result != report.OK {
		t.Fatalf("apply of the writer: %v %+v\n%s", err, written.Findings, log.String())
	}
	planned := func(observe bool) report.Report {
		t.Helper()
		rep, err := Plan(ctx, options("reader", observe))
		if err != nil {
			t.Fatalf("plan: %v\n%s", err, log.String())
		}
		return rep
	}
	reads := func(rep report.Report) (keys []string) {
		for _, k := range rep.Footprint {
			if strings.HasPrefix(k.Key, "real:aws/aws_iam_role/") && k.Mode == "r" {
				keys = append(keys, k.Key)
			}
		}
		return keys
	}

	without := planned(false)
	if without.Result != report.OK || len(reads(without)) != 0 {
		t.Fatalf("without the proxy: %s %v\n%+v\n%s", without.Result, reads(without), without.Findings, log.String())
	}
	log.Reset()
	with := planned(true)
	keys := reads(with)
	if len(keys) == 0 || !strings.HasPrefix(keys[0], "real:aws/aws_iam_role/hmac:") {
		t.Fatalf("the read set has %v\n%+v\n%s", keys, with.Footprint, log.String())
	}
	at := slices.IndexFunc(with.Findings, func(f report.Finding) bool { return f.Code == "REAL_RESOURCE" })
	if with.Result != report.Blocked || at < 0 {
		t.Fatalf("the read does not conflict: %s %+v\n%s", with.Result, with.Findings, log.String())
	}
	finding := with.Findings[at]
	if len(finding.ConflictsWith) != 1 || finding.ConflictsWith[0].Tx != written.Transaction.ID ||
		!slices.ContainsFunc(finding.Keys, func(k report.Key) bool { return slices.Contains(keys, k.Key) && k.Mode == "r" }) {
		t.Errorf("the finding: %+v", finding)
	}
	// The role by the ID and by the natural key, and no other role: the data
	// source that the change does not depend on is not read for it.
	if len(keys) != 2 {
		t.Errorf("the read set has %v", keys)
	}
	// The digest is of the writes, so an approval does not depend on what a
	// plan happened to read.
	if with.Transaction.PlanDigest != without.Transaction.PlanDigest {
		t.Errorf("observing changed the digest of the plan")
	}

	// A data source that looks something up by a value that is marked sensitive:
	// no key with the value, and the whole state.
	f.branch("sensitive", map[string]string{"hidden.tf": `variable "bucket" {
  default   = "` + name + `-hidden"
  sensitive = true
}
variable "key" {
  default   = "dir/hidden-key"
  sensitive = true
}
data "aws_s3_object" "hidden" {
  bucket = var.bucket
  key    = var.key
}
resource "aws_iam_user" "hidden" {
  name = "` + name + `-h"
  tags = { etag = nonsensitive(data.aws_s3_object.hidden.etag) }
}
`})
	hidden, err := Plan(ctx, options("sensitive", true))
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, log.String())
	}
	at = slices.IndexFunc(hidden.Footprint, func(k report.Key) bool { return k.Key == "*" })
	if at < 0 || !strings.Contains(hidden.Footprint[at].Reason, "marked sensitive") ||
		slices.ContainsFunc(hidden.Footprint, func(k report.Key) bool { return strings.HasPrefix(k.Key, "real:aws/aws_s3") }) {
		t.Errorf("a sensitive lookup: %+v\n%s", hidden.Footprint, log.String())
	}

	// Calls that the proxy cannot send on end the plan with an error that says
	// so.
	working := proxyOptions
	proxyOptions = func() proxy.Options {
		return proxy.Options{Transport: answering(func(*http.Request) (*http.Response, error) {
			// A certificate that fails: the provider does not send the call
			// again, so that the test does not wait for its retries.
			return nil, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
		})}
	}
	_, err = Plan(ctx, options("reader", true))
	proxyOptions = working
	if err == nil || !strings.Contains(err.Error(), "the proxy could not reach AWS") {
		t.Errorf("AWS was not reached: %v", err)
	}

	// Nothing of a header or a body is stored or reported.
	doc, err := json.Marshal([]report.Report{written, with})
	if err != nil {
		t.Fatal(err)
	}
	stored := [][]byte{doc, log.Bytes()}
	files, err := filepath.Glob(logFile + "*")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		stored = append(stored, data)
	}
	for _, data := range stored {
		for _, secret := range []string{"session-canary-token", "secret-canary-key", "AKIAIOSFODNN7EXAMPLE", "AWS4-HMAC", "X-Amz-", "Version=2010-05-08"} {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%q was stored or reported", secret)
			}
		}
	}
}

// Without "proxy: observe" no proxy is started.
func TestNoProxyWithoutObserve(t *testing.T) {
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	started := 0
	proxyOptions = func() proxy.Options { started++; return proxy.Options{} }
	var log bytes.Buffer
	at := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	plan := func(observe bool) []byte {
		t.Helper()
		rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Observe: observe, Now: at, Log: &log})
		if err != nil {
			t.Fatal(err)
		}
		doc, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	off := plan(false)
	if started != 0 || strings.Contains(log.String(), "proxy") {
		t.Errorf("a proxy was started without being asked for: %d\n%s", started, log.String())
	}
	// A plan that makes no call reports the same with it and without.
	if on := plan(true); started != 1 || !bytes.Equal(on, off) {
		t.Errorf("started %d times\n%s\n%s", started, on, off)
	}
	// Nothing of this plan is of the aws provider, so there is no warning.
	if !strings.Contains(log.String(), "proxy: observe: 0 calls") || strings.Contains(log.String(), "came through the proxy") {
		t.Errorf("the log of an observation:\n%s", log.String())
	}
}
