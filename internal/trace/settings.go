package trace

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// settings are what the environment says about tracing. The variables that are
// read here are all that are read, beside those by which Go finds a proxy
// (HTTP_PROXY, HTTPS_PROXY, NO_PROXY) and the roots of the system
// (SSL_CERT_FILE, SSL_CERT_DIR).
type settings struct {
	endpoint *url.URL
	headers  http.Header
	compress bool
	// The files of TLS, each with the variable that names it.
	ca, certificate, key file
	service              string
	attributes           []pair
}

type file struct{ variable, name string }

type pair struct{ key, value string }

const prefix, traces = "OTEL_EXPORTER_OTLP_", "OTEL_EXPORTER_OTLP_TRACES_"

// maxFile bounds a file of TLS.
const maxFile = 1 << 20

// exporters are the names that OTEL_TRACES_EXPORTER can have.
var exporters = []string{"otlp", "console", "logging", "zipkin", "jaeger", "none"}

// notAHeader are the names that OTEL_EXPORTER_OTLP_HEADERS may not have: they
// say how a request goes over the connection, or what a proxy is told.
// Content-Type, User-Agent, Host, Content-Length, and Transfer-Encoding are
// those of tfbraid whatever the list says.
var notAHeader = []string{"Connection", "Content-Encoding", "Accept-Encoding", "Expect", "Proxy-Authorization", "Proxy-Connection", "Keep-Alive", "TE", "Trailer", "Upgrade"}

// fromEnvironment reads the standard variables of OpenTelemetry. It returns
// nil where they ask for no traces, and, with one line of the log, where they
// ask in a way that tfbraid does not do. No value is repeated: a header and an
// address can have a secret.
func fromEnvironment(getenv func(string) string, logf func(string, ...any)) *settings {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	// of is a variable of the exporter, in the form for traces if that is set.
	of := func(name string) (variable, value string) {
		if v := get(traces + name); v != "" {
			return traces + name, v
		}
		return prefix + name, get(prefix + name)
	}
	off := func(format string, args ...any) *settings {
		logf("warning: no trace is sent: "+format, args...)
		return nil
	}
	if strings.EqualFold(get("OTEL_SDK_DISABLED"), "true") {
		return nil
	}
	variable, endpoint := of("ENDPOINT")
	if endpoint == "" {
		return nil
	}
	if list := get("OTEL_TRACES_EXPORTER"); list != "" {
		var named []string
		for e := range strings.SplitSeq(strings.ToLower(list), ",") {
			if e = strings.TrimSpace(e); e != "" {
				named = append(named, e)
			}
		}
		if slices.ContainsFunc(named, func(e string) bool { return !slices.Contains(exporters, e) }) {
			logf("warning: OTEL_TRACES_EXPORTER names an exporter that tfbraid does not know; of those it knows, otlp alone sends")
		}
		if !slices.Contains(named, "otlp") {
			return nil
		}
	}
	if name, protocol := of("PROTOCOL"); protocol != "" && !strings.EqualFold(protocol, "http/json") {
		return off("%s asks for another protocol, and tfbraid sends OTLP as JSON over HTTP only (http/json)", name)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return off("%s is no http or https URL", variable)
	}
	if u.User != nil {
		return off("%s has a user or a password in it: give the credentials in OTEL_EXPORTER_OTLP_HEADERS", variable)
	}
	if variable == prefix+"ENDPOINT" {
		// The base of all signals.
		// An escape in it, such as %2F, stays.
		raw := strings.TrimSuffix(u.EscapedPath(), "/") + "/v1/traces"
		if u.Path, err = url.PathUnescape(raw); err != nil {
			return off("%s is no http or https URL", variable)
		}
		u.RawPath = raw
	}
	s := &settings{endpoint: u, headers: http.Header{}, service: get("OTEL_SERVICE_NAME")}
	name, list := of("HEADERS")
	headers, ok := pairs(list)
	for _, h := range headers {
		if slices.ContainsFunc(notAHeader, func(name string) bool { return strings.EqualFold(name, h.key) }) {
			return off("%s names a header that says how the request is sent, and that is not for it to say", name)
		}
		if !token(h.key) || strings.ContainsFunc(h.value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			ok = false
			break
		}
		s.headers.Set(h.key, h.value)
	}
	if !ok {
		// Sending without one of them would be sending without what the
		// collector was to know the job by.
		return off("%s is no list of headers, as name=value,name=value with a value percent-encoded", name)
	}
	variable, compression := of("COMPRESSION")
	switch strings.ToLower(compression) {
	case "gzip":
		s.compress = true
	case "", "none":
	default:
		logf("warning: the trace is not compressed: %s is neither gzip nor none", variable)
	}
	for _, f := range []struct {
		to   *file
		name string
	}{{&s.ca, "CERTIFICATE"}, {&s.certificate, "CLIENT_CERTIFICATE"}, {&s.key, "CLIENT_KEY"}} {
		f.to.variable, f.to.name = of(f.name)
	}
	if (s.certificate.name == "") != (s.key.name == "") {
		return off("a client certificate and its key are given together, or neither: %s and %s", s.certificate.variable, s.key.variable)
	}
	// A value that cannot be read as a whole is none, as the specification of
	// OpenTelemetry has it: nothing of it decides where anything goes.
	if s.attributes, ok = pairs(get("OTEL_RESOURCE_ATTRIBUTES")); !ok {
		s.attributes = nil
		logf("warning: no attribute of OTEL_RESOURCE_ATTRIBUTES is sent: it is no list of name=value,name=value with a value percent-encoded")
	}
	return s
}

// pairs reads name=value,name=value with percent-encoded values. ok is false
// if an entry is none; the others are returned all the same.
func pairs(list string) (out []pair, ok bool) {
	ok = true
	for entry := range strings.SplitSeq(list, ",") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		key, value, found := strings.Cut(entry, "=")
		value, err := url.PathUnescape(strings.TrimSpace(value))
		if key = strings.TrimSpace(key); !found || key == "" || err != nil {
			ok = false
			continue
		}
		out = append(out, pair{key, value})
	}
	return out, ok
}

// token reports whether s can be the name of a header.
func token(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
	})
}

// tlsConfig reads the files that the variables name. They say whom the job
// trusts and who it says it is, so none of them may be of a change: not a file
// that a repository tracks, and none in a checkout, where a step of the job or
// the change itself can have put it. dir is the directory of the command. One
// that cannot be read is an error: the roots of the system do not stand in for
// it. problem then says why, naming the variable and nothing else: it is a
// line of the log and no error, which a report could come to show.
func (s *settings) tlsConfig(ctx context.Context, dir string) (_ *tls.Config, problem string) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	read := func(f file) ([]byte, string) {
		name := f.name
		if !filepath.IsAbs(name) {
			wd, err := os.Getwd()
			if err != nil {
				return nil, "the file of " + f.variable + " cannot be found"
			}
			name = wd + string(filepath.Separator) + name // not cleaned: ".." goes by the links
		}
		if err := config.NotInRepository(ctx, name); err != nil {
			return nil, "the file of " + f.variable + " is one of a repository, or cannot be told from one"
		}
		if in, err := inCheckout(ctx, name, dir); err != nil || in {
			return nil, "the file of " + f.variable + " is in the checkout, or cannot be told to be outside of it"
		}
		var data []byte
		in, err := regular.FollowedPath(name)
		if err == nil {
			defer in.Close()
			data, err = io.ReadAll(io.LimitReader(in, maxFile+1))
		}
		if len(data) > maxFile {
			return nil, "the file of " + f.variable + " is larger than 1 MiB"
		}
		if err != nil {
			return nil, "the file of " + f.variable + " cannot be read"
		}
		return data, ""
	}
	if s.ca.name != "" {
		data, problem := read(s.ca)
		if problem != "" {
			return nil, problem
		}
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM(data) {
			return nil, "the file of " + s.ca.variable + " has no certificate"
		}
	}
	if s.certificate.name != "" {
		certificate, problem := read(s.certificate)
		if problem != "" {
			return nil, problem
		}
		key, problem := read(s.key)
		if problem != "" {
			return nil, problem
		}
		pair, err := tls.X509KeyPair(certificate, key)
		if err != nil {
			return nil, "the files of " + s.certificate.variable + " and " + s.key.variable + " are no certificate and its key"
		}
		c.Certificates = []tls.Certificate{pair}
	}
	return c, ""
}

// inCheckout reports whether the file, or a link on the way to it, is in the
// work tree that dir or the working directory is in, or in the workspace of a
// job of GitHub Actions.
func inCheckout(ctx context.Context, name, dir string) (bool, error) {
	var tops []string
	for _, from := range []string{dir, "."} {
		at, err := config.Locate(ctx, from)
		switch {
		case err == nil:
			tops = append(tops, at.Repo)
		case errors.Is(err, config.ErrNoRepository) || from == dir && !isDirectory(dir):
		default:
			return false, err
		}
	}
	if workspace := os.Getenv("GITHUB_WORKSPACE"); isDirectory(workspace) {
		tops = append(tops, workspace)
	}
	real, links, err := config.Way(name)
	if err != nil {
		return false, nil // whoever reads it says so
	}
	for _, top := range tops {
		top, _, err := config.Way(top)
		if err != nil {
			return false, err
		}
		for _, at := range append(links, real) {
			if config.Under(top, at) {
				return true, nil
			}
		}
	}
	return false, nil
}

func isDirectory(name string) bool {
	info, err := os.Stat(name)
	return err == nil && info.IsDir()
}
