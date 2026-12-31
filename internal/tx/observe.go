package tx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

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

// proxyOptions says how the proxy reaches the servers. A test puts a stand-in
// for them here.
var proxyOptions = func() proxy.Options { return proxy.Options{} }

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
}

// observe starts the proxy and writes the certificates for the engine into the
// private workspace tmp. AWS_CA_BUNDLE replaces what the SDK trusts, so the
// file has, beside the certificate of the run, what the job trusted: its own
// bundle, or else that of the system.
func (opt PlanOptions) observe(tmp string) (*observation, error) {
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
	options.Bundle = job
	started, err := proxy.Start(options)
	if err != nil {
		return nil, errtext.Errorf("proxy: observe: the proxy could not be started: %w", err)
	}
	o := &observation{proxy: started, bundle: filepath.Join(tmp, caFile)}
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

// engine returns dir with its calls sent through the proxy.
func (o *observation) engine(dir *engine.Dir) *engine.Dir {
	url := o.proxy.URL()
	// A NO_PROXY of the job would lead the engine around the proxy, and the plan
	// would go on unobserved. The proxy itself keeps to it on the way out.
	return dir.Seeing(o.bundle, "HTTPS_PROXY="+url, "https_proxy="+url, "NO_PROXY=", "no_proxy=", "AWS_CA_BUNDLE="+o.bundle)
}

// add puts what was read into the footprint, as claims in mode r. A key that
// the change claims already is left as it is: any mode of it excludes whoever
// writes the object, which is all that a read asks for. So the read set only
// grows. A change that holds the whole state, or claims nothing, needs none.
func (o *observation) add(found *discover.Result, policy *verify.Policy, logf func(string, ...any)) {
	seen := o.proxy.Seen()
	claimed := map[footprint.Key]bool{}
	for _, c := range found.Claims {
		claimed[c.Key] = true
	}
	added := 0
	if len(found.Claims) > 0 && !claimed[footprint.All] {
		for _, r := range seen.Reads {
			// The proxy decodes the calls of AWS alone, whose provider is aws.
			var claims []footprint.Claim
			if r.Key != "" {
				claims = policy.ReadTogether("aws", r.Type, []string{"bucket", "key"}, []string{r.Bucket, r.Key}, r.Service)
			} else {
				claims = policy.Read("aws", r.Type, r.ID, r.Name, r.Service)
			}
			for _, c := range claims {
				if !claimed[c.Key] {
					claimed[c.Key], added = true, added+1
					found.Claims = append(found.Claims, c)
				}
			}
		}
	}
	if seen.Calls == 0 && seen.Tunnels == 0 {
		logf("warning: proxy: observe: no call of the plan came through the proxy, so nothing was added to the read set. " +
			"Endpoints over plain HTTP or on this machine, " +
			"and https_proxy or no_proxy in a provider block all lead around it")
		return
	}
	logf("proxy: observe: %d calls of the plan were seen, of which %d could not be decoded, and %d connections to other hosts were passed on unread. "+
		"What was not decoded adds nothing to the read set; %d keys were added", seen.Calls, seen.Unknown, seen.Tunnels, added)
}
