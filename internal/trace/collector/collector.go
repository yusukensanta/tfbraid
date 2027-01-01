// Package collector is an OTLP endpoint on the loopback address for tests: it
// takes what tfbraid sends and reads it.
package collector

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Span is a span as it arrived.
type Span struct {
	TraceID, SpanID, ParentSpanID, Name string
	Start                               int64 `json:"startTimeUnixNano,string"`
	End                                 int64 `json:"endTimeUnixNano,string"`
	Kind                                int
	Attributes                          []Attribute
	Links                               []struct{ TraceID, SpanID string }
	Status                              struct{ Code int }
}

// Attribute is a name with a string or a number.
type Attribute struct {
	Key   string
	Value struct{ StringValue, IntValue *string }
}

func (a Attribute) text() string {
	if a.Value.StringValue != nil {
		return *a.Value.StringValue
	}
	if a.Value.IntValue != nil {
		return *a.Value.IntValue
	}
	return ""
}

// Attrs returns the attributes of the span by their names.
func (s Span) Attrs() map[string]string { return byName(s.Attributes) }

func byName(list []Attribute) map[string]string {
	out := map[string]string{}
	for _, a := range list {
		out[a.Key] = a.text()
	}
	return out
}

// Request is one request as it arrived.
type Request struct {
	// URI is the path as it was written in the request.
	Path, URI, Proto string
	Header           http.Header
	// Body is the JSON, decompressed.
	Body     []byte
	Resource map[string]string
	Spans    []Span
}

// Collector records the requests of a server.
type Collector struct {
	// Answer, if set, answers a request in place of "200 {}". It is called
	// after the request is recorded.
	Answer func(w http.ResponseWriter, n int)

	mu       sync.Mutex
	requests []Request
}

// ServeHTTP records a request.
func (c *Collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body = z
	}
	data, _ := io.ReadAll(body)
	var doc struct {
		ResourceSpans []struct {
			Resource   struct{ Attributes []Attribute }
			ScopeSpans []struct{ Spans []Span }
		}
	}
	got := Request{Path: r.URL.Path, URI: r.RequestURI, Proto: r.Proto, Header: r.Header, Body: data}
	if err := json.Unmarshal(data, &doc); err == nil {
		for _, rs := range doc.ResourceSpans {
			got.Resource = byName(rs.Resource.Attributes)
			for _, ss := range rs.ScopeSpans {
				got.Spans = append(got.Spans, ss.Spans...)
			}
		}
	}
	c.mu.Lock()
	c.requests = append(c.requests, got)
	n := len(c.requests)
	c.mu.Unlock()
	if c.Answer != nil {
		c.Answer(w, n)
		return
	}
	io.WriteString(w, "{}")
}

// Start returns a collector that listens until the test ends, and its URL.
func Start(t testing.TB) (*Collector, string) {
	c := &Collector{}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	return c, server.URL
}

// Requests returns what arrived, and Take forgets it as well.
func (c *Collector) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

// Take returns the spans that arrived since the last call.
func (c *Collector) Take() (spans []Span) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.requests {
		spans = append(spans, r.Spans...)
	}
	c.requests = nil
	return spans
}

// Text is all the text of the requests.
func (c *Collector) Text() string {
	var out strings.Builder
	for _, r := range c.Requests() {
		out.Write(r.Body)
	}
	return out.String()
}
