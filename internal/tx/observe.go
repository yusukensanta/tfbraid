package tx

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/regular"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// This file is "proxy: observe" (DESIGN.md 13.5, layer 2): the plan that reads
// the real objects goes through the proxy of package proxy, and what it read
// is added to the read set of the transaction.

// applyCAFile is caFile for the proxy of the apply, in the same workspace.
const applyCAFile = "proxy-apply-ca.pem"

// proxyOptions says how the proxy reaches the servers. A test puts a stand-in
// for them here.
var proxyOptions = func() proxy.Options { return proxy.Options{} }

// observedPlanBound is how long the plan that goes through the proxy may take.
// A test shortens it.
var observedPlanBound = proxy.Lifetime

// caFile is the file in the private workspace of a run with the certificates
// that the engine of the plan trusts.
const caFile = "proxy-ca.pem"

// systemBundles are where systems keep the certificates that they trust, in
// one file.
var systemBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", "/etc/ssl/ca-bundle.pem", "/etc/ssl/cert.pem",
}

// observation is the proxy of one run.
type observation struct {
	proxy *proxy.Proxy
	// bundle is the file that the engine gets as AWS_CA_BUNDLE.
	bundle string
	// hidden says that the job's NO_PROXY keeps calls to AWS from the proxy.
	hidden bool
}

// observe starts the proxy and writes the certificates for the engine into the
// private workspace tmp. AWS_CA_BUNDLE replaces what the SDK trusts, so the
// file has, beside the certificate of the run, what the job trusted: its own
// bundle, or else that of the system.
func (opt PlanOptions) observe(tmp string) (*observation, error) {
	return opt.startProxy(tmp, caFile, nil)
}

// startProxy is observe with the name of the file for the certificates, and
// for the proxy of an apply its guard.
func (opt PlanOptions) startProxy(tmp, caFile string, guard proxy.Guard) (*observation, error) {
	var job []byte
	if name := os.Getenv("AWS_CA_BUNDLE"); name != "" {
		path, told := from(opt.Dir, name)
		if !told {
			return nil, errtext.Errorf("AWS_CA_BUNDLE names the path %s, of which tfbraid cannot tell which file it is: write the whole path", errtext.Name(name))
		}
		data, err := regular.ReadPath(path)
		if err != nil {
			return nil, errtext.Errorf("read the file that AWS_CA_BUNDLE names: %w", err)
		}
		job = data
	}
	trusted := job
	if trusted == nil {
		for _, name := range append([]string{os.Getenv("SSL_CERT_FILE")}, systemBundles...) {
			if name == "" {
				continue
			}
			data, err := regular.ReadPath(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, errtext.Errorf("read the certificates of the system: %w", err)
			}
			trusted = data
			break
		}
	}
	options := proxyOptions()
	options.Bundle, options.Guard = job, guard
	started, err := proxy.Start(options)
	if err != nil {
		return nil, errtext.Errorf("proxy: observe: the proxy could not be started: %w", err)
	}
	// As Go takes them: the first that is not empty.
	noProxy := cmp.Or(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))
	o := &observation{proxy: started, bundle: filepath.Join(tmp, caFile), hidden: noProxyHides(noProxy, proxy.Decoded)}
	dir, err := os.OpenRoot(tmp)
	if err == nil {
		err = errors.Join(writeNew(dir, caFile, slices.Concat(started.Certificate(), trusted)), dir.Close())
	}
	if err != nil {
		started.Close()
		return nil, err
	}
	return o, nil
}

// engine returns dir with its calls sent through the proxy. Nothing else of the
// job's environment is changed: what it reaches directly, or through a proxy of
// its own over plain HTTP, stays so.
func (o *observation) engine(dir *engine.Dir) *engine.Dir {
	url := o.proxy.URL()
	return dir.Seeing(o.bundle, "HTTPS_PROXY="+url, "https_proxy="+url, "AWS_CA_BUNDLE="+o.bundle)
}

// add puts what was read into the footprint, as claims in mode r. A key that
// the change claims already is left as it is: any mode of it excludes whoever
// writes the object, which is all that a read asks for. So the read set only
// grows. A change that holds the whole state, or claims nothing, needs none.
//
// Three things take the whole state instead of a key: a NO_PROXY of the job that
// keeps calls to AWS from the proxy, so that the reads are not known; more reads
// than are kept (proxy.MaxReads); and an object that is named by a value which a
// plan marks as sensitive, since a key would store it.
func (o *observation) add(found *discover.Result, in discover.Input, policy *verify.Policy, logf func(string, ...any)) {
	seen := o.proxy.Seen()
	claimed := map[footprint.Key]bool{}
	for _, c := range found.Claims {
		claimed[c.Key] = true
	}
	added, whole := 0, ""
	if len(found.Claims) > 0 && !claimed[footprint.All] {
		sensitive := sensitiveIn(in.Base, in.Head, in.Final)
		var claims []footprint.Claim
		switch {
		case o.hidden:
			whole = verify.ObservedRead + ": NO_PROXY of the job keeps calls to AWS from the proxy, so what the plan reads is not known, " +
				"and the whole state is held"
		case seen.Over:
			whole = fmt.Sprintf("%s: more than %d objects were read, of %d that its calls named, so the whole state is held",
				verify.ObservedRead, proxy.MaxReads, seen.Named)
		}
		for _, r := range seen.Reads {
			if whole != "" {
				break
			}
			for _, id := range []string{r.ID, r.Bucket, r.Key} {
				if where, marked := sensitive.names(id); marked && whole == "" {
					whole = verify.ObservedRead + ": " + r.Service + ": an object is named by a value that is marked sensitive in " + where +
						", and keys are published, so the whole state is held"
				}
			}
			if whole != "" {
				break
			}
			// The proxy decodes the calls of AWS alone, whose provider is aws.
			if r.Key != "" {
				claims = append(claims, policy.ReadTogether("aws", r.Type, []string{"bucket", "key"}, []string{r.Bucket, r.Key}, r.Service)...)
			} else {
				claims = append(claims, policy.Read("aws", r.Type, r.ID, r.Name, r.Service)...)
			}
		}
		if whole != "" {
			claims = []footprint.Claim{{Key: footprint.All, Mode: footprint.Write, Reason: whole}}
			logf("proxy: observe: %s", strings.TrimPrefix(whole, verify.ObservedRead+": "))
		}
		for _, c := range claims {
			if !claimed[c.Key] {
				claimed[c.Key], added = true, added+1
				found.Claims = append(found.Claims, c)
			}
		}
	}
	logf("proxy: observe: %d calls of the plan were seen, of which %d could not be decoded, and %d connections to other hosts were passed on unread. "+
		"What was not decoded adds nothing to the read set; %d keys were added", seen.Calls, seen.Unknown, seen.Tunnels, added)
	for _, service := range servicesOf(in.Final) {
		if seen.Services[service] == 0 {
			logf("warning: proxy: observe: the plan has resources or data sources of "+service+" of the aws provider, and no call to "+
				"%s came through the proxy, so nothing that they read there was added to the read set. Endpoints over plain HTTP, "+
				"on this machine, or of another form than those of AWS, and NO_PROXY, or https_proxy or no_proxy in a provider block, "+
				"lead around it", service)
		}
	}
}

// ec2Types are the resource types that the provider manages through EC2, by
// their whole name, and ec2Prefixes by how their names begin.
var (
	ec2Types = []string{
		"aws_ami", "aws_eip", "aws_instance", "aws_instances", "aws_internet_gateway", "aws_nat_gateway", "aws_route",
		"aws_route_table", "aws_route_table_association", "aws_security_group", "aws_security_groups", "aws_subnet",
		"aws_subnets", "aws_vpc", "aws_vpcs",
	}
	ec2Prefixes = []string{"aws_ec2_", "aws_ebs_", "aws_network_acl", "aws_network_interface", "aws_vpc_security_group_", "aws_vpc_endpoint"}
)

// serviceOfType returns which of the decoded services the provider asks for
// objects of a type, or "". It names those that it is sure of: it is for a
// warning.
func serviceOfType(typ string) string {
	switch {
	case typ == "aws_iam_policy_document": // it makes no call
		return ""
	case strings.HasPrefix(typ, "aws_iam_"):
		return "IAM"
	case strings.HasPrefix(typ, "aws_s3_") && !strings.HasPrefix(typ, "aws_s3_access") && !strings.HasPrefix(typ, "aws_s3_account"):
		return "S3"
	case slices.Contains(ec2Types, typ), slices.ContainsFunc(ec2Prefixes, func(p string) bool { return strings.HasPrefix(typ, p) }):
		return "EC2"
	}
	return ""
}

// servicesOf returns the services of the resources and data sources of the aws
// provider that a plan has, sorted.
func servicesOf(p *tfjson.Plan) []string {
	if p == nil {
		return nil
	}
	var out []string
	add := func(provider, typ string) {
		if service := serviceOfType(typ); service != "" && verify.Scope(provider) == "aws" {
			out = append(out, service)
		}
	}
	for _, rc := range p.ResourceChanges {
		add(rc.ProviderName, rc.Type)
	}
	var walk func(*tfjson.StateModule)
	walk = func(m *tfjson.StateModule) {
		if m == nil {
			return
		}
		for _, r := range m.Resources {
			add(r.ProviderName, r.Type)
		}
		for _, child := range m.ChildModules {
			walk(child)
		}
	}
	if p.PriorState != nil && p.PriorState.Values != nil {
		walk(p.PriorState.Values.RootModule)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// reached is how a command ends a plan that was observed: it says in the log
// what did not reach its server, and where the plan failed and calls to AWS
// were among that, the error says so. Nothing of a host or a path is said.
func (o *observation) reached(err error, logf func(string, ...any)) error {
	f := o.proxy.Seen().Failures
	if f == (proxy.Failures{}) {
		return err
	}
	logf("warning: proxy: observe: calls to AWS that the proxy could not send on: %d did not connect, %d had a certificate that failed, "+
		"%d timed out, %d failed otherwise; and %d connections to other hosts did not open", f.Dial, f.Certificate, f.Timeout, f.Other, f.Tunnel)
	if err == nil || f.AWS() == 0 {
		return err
	}
	return errtext.Errorf("proxy: observe: the proxy could not reach AWS (%d calls did not connect, %d had a certificate that failed, "+
		"%d timed out, %d failed otherwise): %w", f.Dial, f.Certificate, f.Timeout, f.Other, err)
}
