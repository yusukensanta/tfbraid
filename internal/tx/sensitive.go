package tx

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	tfjson "github.com/hashicorp/terraform-json"
)

// sensitivePart is the length from which a marked value counts where it is a
// part of an ID, or an ID is a part of it. A shorter one, such as "prod", is a
// part of too many names that have nothing to do with it.
const sensitivePart = 8

// sensitiveValues are the values that the plans, and the states that they are
// made from, mark as sensitive, in lower case, each with where it is marked.
// An ID that the proxy saw comes from a request, which says nothing about
// that: it is compared with these (DESIGN.md 13.5).
type sensitiveValues struct {
	// whole are the values as they are, and ends the last parts of those that
	// are an ARN or a path.
	whole, ends map[string]string
}

// names reports whether an ID is named by a marked value, and where that is
// marked: the ID is the value; or it is the last part of a value that is an
// ARN or a path; or a part of it, between slashes and colons, is the value.
// The parts have to be of sensitivePart characters. Upper and lower case count
// as one.
func (s sensitiveValues) names(id string) (where string, ok bool) {
	id = strings.ToLower(id)
	if where, ok = s.whole[id]; ok {
		return where, true
	}
	if where, ok = s.ends[id]; ok {
		return where, true
	}
	for _, part := range idParts(id) {
		if where, ok = s.whole[part]; ok && utf8.RuneCountInString(part) >= sensitivePart {
			return where, true
		}
	}
	return "", false
}

// idParts are the parts of an ID or a value, between slashes and colons. Of an
// ARN, its fixed fields are none: the partition, the service, the region, the
// account, and the type of the resource in front of its name.
func idParts(id string) []string {
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == ':' })
	}
	if fields := strings.SplitN(id, ":", 6); len(fields) == 6 && fields[0] == "arn" {
		resource := split(fields[5])
		if len(resource) > 1 {
			resource = resource[1:]
		}
		return resource
	}
	return split(id)
}

// sensitiveIn collects them from the plans, a nil one among them.
func sensitiveIn(plans ...*tfjson.Plan) sensitiveValues {
	s := sensitiveValues{map[string]string{}, map[string]string{}}
	for _, p := range plans {
		if p == nil {
			continue
		}
		for _, changes := range [][]*tfjson.ResourceChange{p.ResourceChanges, p.ResourceDrift} {
			for _, rc := range changes {
				if c := rc.Change; c != nil {
					s.marked(c.Before, c.BeforeSensitive, rc.Address, "")
					s.marked(c.After, c.AfterSensitive, rc.Address, "")
				}
			}
		}
		for name, c := range p.OutputChanges {
			s.marked(c.Before, c.BeforeSensitive, "output."+name, "")
			s.marked(c.After, c.AfterSensitive, "output."+name, "")
		}
		if p.PriorState != nil {
			s.state(p.PriorState.Values)
		}
		s.state(p.PlannedValues)
		if p.Config != nil {
			s.module(p.Config.RootModule, p.Variables, "")
		}
	}
	return s
}

func (s sensitiveValues) state(v *tfjson.StateValues) {
	if v == nil {
		return
	}
	for name, out := range v.Outputs {
		if out.Sensitive {
			s.all(out.Value, "output."+name, "")
		}
	}
	var walk func(*tfjson.StateModule)
	walk = func(m *tfjson.StateModule) {
		if m == nil {
			return
		}
		for _, r := range m.Resources {
			var marks any
			if len(r.SensitiveValues) > 0 && json.Unmarshal(r.SensitiveValues, &marks) == nil {
				s.marked(map[string]any(r.AttributeValues), marks, r.Address, "")
			}
		}
		for _, child := range m.ChildModules {
			walk(child)
		}
	}
	walk(v.RootModule)
}

// module takes the values of the variables that are declared sensitive: those
// that the plan has for the root module, and in every module the defaults.
func (s sensitiveValues) module(m *tfjson.ConfigModule, given map[string]*tfjson.PlanVariable, prefix string) {
	if m == nil {
		return
	}
	for name, v := range m.Variables {
		if !v.Sensitive {
			continue
		}
		s.all(v.Default, prefix+"var."+name, "")
		if value := given[name]; value != nil {
			s.all(value.Value, prefix+"var."+name, "")
		}
	}
	for callName, call := range m.ModuleCalls {
		if call.Module == nil {
			continue
		}
		below := prefix + "module." + callName + "."
		for name, v := range call.Module.Variables {
			if e := call.Expressions[name]; v.Sensitive && e != nil && e.ExpressionData != nil {
				s.all(e.ConstantValue, below+"var."+name, "")
			}
		}
		s.module(call.Module, nil, below)
	}
}

// step is a part of a path that can be the name of an attribute. A key of a map
// that is none can be a value of anything.
var step = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func pathStep(path, name string) string {
	if !step.MatchString(name) {
		name = "*"
	}
	if path == "" {
		return name
	}
	return path + "." + name
}

// marked takes the values of v that marks, in the shape of the plan JSON, has
// as sensitive: true in place of a value, or of what holds it.
func (s sensitiveValues) marked(v, marks any, address, path string) {
	switch m := marks.(type) {
	case bool:
		if m {
			s.all(v, address, path)
		}
	case map[string]any:
		object, _ := v.(map[string]any)
		for k, mark := range m {
			s.marked(object[k], mark, address, pathStep(path, k))
		}
	case []any:
		list, _ := v.([]any)
		for i, mark := range m {
			if i < len(list) {
				s.marked(list[i], mark, address, pathStep(path, strconv.Itoa(i)))
			}
		}
	}
}

// all takes every text and number of a value that is marked at a path. The
// path ends at the mark: what is below it is part of the value.
func (s sensitiveValues) all(v any, address, path string) {
	where := address
	if path != "" {
		where += " at " + path
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			s.add(v, where)
		case json.Number:
			s.add(v.String(), where)
		case float64:
			s.add(strconv.FormatFloat(v, 'f', -1, 64), where)
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				walk(v[k])
			}
		case []any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(v)
}

func (s sensitiveValues) add(value, where string) {
	if value == "" {
		return
	}
	value = strings.ToLower(value)
	// The same of several marks is said of the first in order, whatever order
	// the plan is read in.
	put := func(m map[string]string, key string) {
		if old, ok := m[key]; !ok || where < old {
			m[key] = where
		}
	}
	put(s.whole, value)
	if strings.HasPrefix(value, "arn:") || strings.Contains(value, "/") {
		if p := idParts(value); len(p) > 0 && utf8.RuneCountInString(p[len(p)-1]) >= sensitivePart {
			put(s.ends, p[len(p)-1])
		}
	}
}
