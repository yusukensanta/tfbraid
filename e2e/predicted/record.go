package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
)

// request is one HTTP request that the provider sent.
type request struct {
	Invocation string // the ID that the AWS SDK gives one call and its retries
	Method     string
	Path       string // still percent-encoded
	Query      url.Values
	Type       string // the content type
	Body       []byte
	Answer     []byte // kept for EC2's associations (answers.go)
}

// recorder is an HTTP proxy in front of the emulator that keeps what passes
// through it. It listens on loopback only.
type recorder struct {
	URL string

	mu       sync.Mutex
	requests []*request
	refused  []string
	first    chan struct{} // closed by the next request, if somebody waits for it
	server   *http.Server
}

// requestKey is the key under which a request has its record in its context.
type requestKey struct{}

// newRecorder starts a recorder. The account is one for this recorder alone:
// moto keeps what it holds by account, so cases that run side by side do not
// meet there.
func newRecorder(emulator *url.URL, account string) (*recorder, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &recorder{URL: "http://" + listener.Addr().String()}
	own := listener.Addr().String()
	forward := &httputil.ReverseProxy{
		// The Host header stays the one of the recorder: the emulator makes
		// the URLs that it returns from it, such as that of a queue, and the
		// calls to those must come here as well.
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(emulator)
			p.Out.Host = p.In.Host
			p.Out.Header.Set("X-Moto-Account-Id", account)
		},
		ModifyResponse: func(resp *http.Response) error {
			if !strings.Contains(resp.Header.Get("Content-Type"), "xml") {
				return nil
			}
			answer, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(answer))
			r.mu.Lock()
			defer r.mu.Unlock()
			resp.Request.Context().Value(requestKey{}).(*request).Answer = answer
			return err
		},
	}
	r.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, in *http.Request) {
		// The recorder is also the engine's proxy for everything that is not
		// on loopback. Such a request would leave the machine: it is refused,
		// and the run fails.
		if in.Method == http.MethodConnect || in.URL.IsAbs() && in.URL.Host != own {
			r.mu.Lock()
			r.refused = append(r.refused, in.Method+" "+in.Host)
			r.mu.Unlock()
			http.Error(w, "nothing may leave the machine", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(in.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		in.Body = io.NopCloser(bytes.NewReader(body))
		in.ContentLength = int64(len(body))
		kept := &request{
			Invocation: in.Header.Get("Amz-Sdk-Invocation-Id"), Method: in.Method, Path: in.URL.EscapedPath(), Query: in.URL.Query(),
			Type: in.Header.Get("Content-Type"), Body: body,
		}
		r.mu.Lock()
		r.requests = append(r.requests, kept)
		if r.first != nil {
			close(r.first)
			r.first = nil
		}
		r.mu.Unlock()
		forward.ServeHTTP(w, in.WithContext(context.WithValue(in.Context(), requestKey{}, kept)))
	})}
	go r.server.Serve(listener)
	return r, nil
}

func (r *recorder) close() { r.server.Close() }

// next returns a channel that the next request closes. One caller at a time.
func (r *recorder) next() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.first = make(chan struct{})
	return r.first
}

// take returns what was recorded since the last call, and what was refused.
func (r *recorder) take() ([]*request, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	requests, refused := r.requests, r.refused
	r.requests, r.refused = nil, nil
	return requests, refused
}

// origin is what the provider's log says about one call to AWS.
type origin struct {
	Operation string // service and action, such as EC2/CreateRoute
	Type      string // the resource type that the provider worked on
}

// The fields of a line of the provider's log. Their order changes from line
// to line, and a value with a space in it is quoted.
var (
	logStart      = regexp.MustCompile(`^\d{4}-\d\d-\d\dT`)
	logInvocation = regexp.MustCompile(` http\.request\.header\.amz_sdk_invocation_id=(\S+)`)
	logOperation  = regexp.MustCompile(` rpc\.method=("[^"]+"|\S+)`)
	logType       = regexp.MustCompile(` tf_resource_type=(\S+)`)
)

// origins reads the log that the provider writes at level DEBUG. The wire
// alone does not tell which resource a call was made for, and the log alone is
// no proof that nothing else was sent: so the recorder has the calls, and the
// log says where each came from.
func origins(logFile string) (map[string]origin, error) {
	f, err := os.Open(logFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // nothing was logged, so nothing may have been sent
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]origin{}
	entry := ""
	end := func() {
		if strings.Contains(entry, "HTTP Request Sent") {
			if id := field(logInvocation, entry); id != "" {
				out[id] = origin{Operation: field(logOperation, entry), Type: field(logType, entry)}
			}
		}
		entry = ""
	}
	for lines := bufio.NewReader(f); ; {
		line, err := lines.ReadString('\n')
		// An entry begins with its time. A value with several lines goes on
		// below, each line of it behind a bar, and the other fields after it.
		if logStart.MatchString(line) {
			end()
		}
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			entry += " " + strings.TrimSpace(line)
		}
		if err == io.EOF {
			end()
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func field(re *regexp.Regexp, line string) string {
	if m := re.FindStringSubmatch(line); m != nil {
		return strings.Trim(m[1], `"`)
	}
	return ""
}

// call is one call to AWS: a request, and where it came from.
type call struct {
	origin
	Request *request
}

// calls joins the requests with the log. A request that the log does not
// explain is an error: nobody could say whether it was predicted. The retries
// of one call are one call. whole says that every call in the log must be among
// the requests: one that went past the recorder would be compared with nothing.
func calls(requests []*request, logFile string, whole bool) ([]call, error) {
	from, err := origins(logFile)
	if err != nil {
		return nil, err
	}
	var out []call
	seen := map[string]bool{}
	for _, r := range requests {
		o, ok := from[r.Invocation]
		if !ok || o.Operation == "" {
			return nil, fmt.Errorf("the provider sent %s %s, and its log does not say what for", r.Method, r.Path)
		}
		if !seen[r.Invocation] {
			seen[r.Invocation] = true
			out = append(out, call{origin: o, Request: r})
		}
	}
	for id, o := range from {
		if whole && !seen[id] {
			return nil, fmt.Errorf("the log of the provider has a call of %s for %s that did not pass the recorder", o.Operation, o.Type)
		}
	}
	return out, nil
}
