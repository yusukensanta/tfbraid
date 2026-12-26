package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// params are the parameters of a call by name, whatever protocol the service
// speaks. A parameter inside another has a dot between the names, and the
// place in a list is left out, so a name can have several values:
// ResourceId.1 and ResourceId.2 are both ResourceId.
type params map[string][]string

func (p params) add(name, value string) { p[name] = append(p[name], value) }

// decode reads the parameters of a request. path is the pattern of its path
// in the model of the API, such as /{Bucket}/{Key+}.
func decode(r *request, path string) (params, error) {
	p := params{}
	if err := p.path(path, r.Path); err != nil {
		return nil, err
	}
	for name, values := range r.Query {
		p[name] = append(p[name], values...)
	}
	kind, _, _ := strings.Cut(r.Type, ";")
	var err error
	switch {
	case len(r.Body) == 0:
	case kind == "application/x-www-form-urlencoded":
		err = p.form(r.Body)
	case strings.HasSuffix(kind, "json") || strings.HasPrefix(kind, "application/x-amz-json"):
		err = p.json(r.Body)
	case kind == "application/cbor":
		var v any
		v, err = decodeCBOR(r.Body)
		p.flatten("", v)
	case strings.HasSuffix(kind, "/xml"):
		err = p.xml(r.Body)
	}
	return p, err
}

// path takes the parameters out of a path. A name that ends in + takes the
// rest of the path.
func (p params) path(pattern, path string) error {
	if pattern == "" {
		return nil
	}
	have := strings.Split(strings.Trim(path, "/"), "/")
	for i, want := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if i >= len(have) {
			return fmt.Errorf("the path %s does not fit %s", path, pattern)
		}
		name, isName := strings.CutPrefix(want, "{")
		if !isName {
			if have[i] != want {
				return fmt.Errorf("the path %s does not fit %s", path, pattern)
			}
			continue
		}
		name = strings.TrimSuffix(name, "}")
		part := have[i]
		if rest, greedy := strings.CutSuffix(name, "+"); greedy {
			name, part = rest, strings.Join(have[i:], "/")
		}
		value, err := url.PathUnescape(part)
		if err != nil {
			return err
		}
		p.add(name, value)
	}
	return nil
}

func (p params) form(body []byte) error {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		var kept []string
		for _, step := range strings.Split(name, ".") {
			// Lists are written as Name.1 or Name.member.1.
			if _, err := strconv.Atoi(step); err != nil && step != "member" {
				kept = append(kept, step)
			}
		}
		for _, v := range values[name] {
			p.add(strings.Join(kept, "."), v)
		}
	}
	return nil
}

func (p params) json(body []byte) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return err
	}
	p.flatten("", v)
	return nil
}

func (p params) flatten(at string, v any) {
	switch v := v.(type) {
	case map[string]any:
		for name, inner := range v {
			p.flatten(strings.TrimPrefix(at+"."+name, "."), inner)
		}
	case []any:
		for _, inner := range v {
			p.flatten(at, inner)
		}
	case nil:
	default:
		p.add(at, fmt.Sprint(v))
	}
}

// xml reads the elements that hold text. The name of the root is left out: it
// is that of the request.
func (p params) xml(body []byte) error {
	document, err := parseXML(body)
	if err != nil {
		return err
	}
	var walk func(at string, e element)
	walk = func(at string, e element) {
		if text := strings.TrimSpace(e.Text); text != "" && at != "" {
			p.add(at, text)
		}
		for _, c := range e.Children {
			walk(strings.TrimPrefix(at+"."+c.Name, "."), c)
		}
	}
	for _, root := range document.Children {
		walk("", root)
	}
	return nil
}
