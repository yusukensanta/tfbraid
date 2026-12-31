package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

type toEmulator string

// RoundTrip sends a call for AWS to the emulator, with its Host as it was.
func (e toEmulator) RoundTrip(r *http.Request) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host = "http", string(e)
	return http.DefaultTransport.RoundTrip(out)
}

// emulatedAWS makes moto, which TFBRAID_TEST_MOTO names, the whole of AWS for
// this test: for the engines that are not observed, through a proxy of the
// job that stands for the internet, and for the proxy of tfbraid. Nothing of
// the test can reach AWS.
func emulatedAWS(t *testing.T) {
	t.Helper()
	moto := os.Getenv("TFBRAID_TEST_MOTO")
	if moto == "" {
		t.Skip("TFBRAID_TEST_MOTO is not set")
	}
	moto = strings.TrimPrefix(moto, "http://")
	if host, _, err := net.SplitHostPort(moto); err != nil || !net.ParseIP(host).IsLoopback() {
		t.Fatalf("TFBRAID_TEST_MOTO must be an address of loopback, not %q", moto)
	}
	nowhere := func(context.Context, string) (net.Conn, error) { return nil, errors.New("not part of the test") }
	stands := proxy.Options{Transport: toEmulator(moto), Dial: nowhere}
	internet, err := proxy.Start(stands)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(internet.Close)
	bundle := filepath.Join(t.TempDir(), "internet.pem")
	roots, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, slices.Concat(internet.Certificate(), roots), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"HTTPS_PROXY": internet.URL(), "https_proxy": internet.URL(), "AWS_CA_BUNDLE": bundle,
		// Where init fetches a provider from, if there is no mirror.
		"NO_PROXY": "registry.opentofu.org,registry.terraform.io,releases.hashicorp.com,github.com,objects.githubusercontent.com", "no_proxy": "",
		"AWS_ACCESS_KEY_ID": "AKIAIOSFODNN7EXAMPLE", "AWS_SECRET_ACCESS_KEY": "secret-canary-key", "AWS_SESSION_TOKEN": "session-canary-token",
		"AWS_REGION": "us-east-1", "AWS_PROFILE": "", "AWS_CONFIG_FILE": os.DevNull, "AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL": "",
	} {
		t.Setenv(name, value)
	}
	for _, name := range []string{"AWS_ENDPOINT_URL", "AWS_PROFILE"} {
		os.Unsetenv(name) // t.Setenv above puts it back
	}
	old := proxyOptions
	proxyOptions = func() proxy.Options { return stands }
	t.Cleanup(func() { proxyOptions = old })
}

// An object that a data source reads is in the read set, and the read conflicts
// with a reservation that writes the object, though the two share no address
// (DESIGN.md 13.5, layer 2). With the AWS provider against moto.
func TestObserveDataSourceRead(t *testing.T) {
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
	if !strings.Contains(log.String(), "no call of the plan came through the proxy") {
		t.Errorf("an observation of nothing is not said:\n%s", log.String())
	}
}
