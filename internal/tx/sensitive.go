package tx

import (
	"encoding/json"
	"strconv"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"
)

// sensitiveValues are the values that the plans, and the states that they are
// made from, mark as sensitive, in lower case. An ID that the proxy saw comes
// from a request, which says nothing about that: it is compared with these
// (DESIGN.md 13.5).
type sensitiveValues map[string]bool

// names reports whether an ID is, or has as a part between slashes and colons,
// a value that is marked sensitive. Upper and lower case count as one.
func (s sensitiveValues) names(id string) bool {
	id = strings.ToLower(id)
	if s[id] {
		return true
	}
	for _, part := range strings.FieldsFunc(id, func(r rune) bool { return r == '/' || r == ':' }) {
		if s[part] {
			return true
		}
	}
	return false
}

// sensitiveIn collects them from the plans, a nil one among them.
func sensitiveIn(plans ...*tfjson.Plan) sensitiveValues {
	s := sensitiveValues{}
	for _, p := range plans {
		if p == nil {
			continue
		}
		for _, changes := range [][]*tfjson.ResourceChange{p.ResourceChanges, p.ResourceDrift} {
			for _, rc := range changes {
				s.change(rc.Change)
			}
		}
		for _, change := range p.OutputChanges {
			s.change(change)
		}
		if p.PriorState != nil {
			s.state(p.PriorState.Values)
		}
		s.state(p.PlannedValues)
		if p.Config != nil {
			s.module(p.Config.RootModule, p.Variables)
		}
	}
	return s
}

func (s sensitiveValues) change(c *tfjson.Change) {
	if c != nil {
		s.marked(c.Before, c.BeforeSensitive)
		s.marked(c.After, c.AfterSensitive)
	}
}

func (s sensitiveValues) state(v *tfjson.StateValues) {
	if v == nil {
		return
	}
	for _, out := range v.Outputs {
		if out.Sensitive {
			s.all(out.Value)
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
				s.marked(map[string]any(r.AttributeValues), marks)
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
func (s sensitiveValues) module(m *tfjson.ConfigModule, given map[string]*tfjson.PlanVariable) {
	if m == nil {
		return
	}
	for name, v := range m.Variables {
		if !v.Sensitive {
			continue
		}
		s.all(v.Default)
		if value := given[name]; value != nil {
			s.all(value.Value)
		}
	}
	for _, call := range m.ModuleCalls {
		if call.Module == nil {
			continue
		}
		for name, v := range call.Module.Variables {
			if e := call.Expressions[name]; v.Sensitive && e != nil && e.ExpressionData != nil {
				s.all(e.ConstantValue)
			}
		}
		s.module(call.Module, nil)
	}
}

// marked takes the values of v that marks, in the shape of the plan JSON, has
// as sensitive: true in place of a value, or of what holds it.
func (s sensitiveValues) marked(v, marks any) {
	switch m := marks.(type) {
	case bool:
		if m {
			s.all(v)
		}
	case map[string]any:
		object, _ := v.(map[string]any)
		for k, below := range m {
			s.marked(object[k], below)
		}
	case []any:
		list, _ := v.([]any)
		for i, below := range m {
			if i < len(list) {
				s.marked(list[i], below)
			}
		}
	}
}

// all takes every text and number of a value.
func (s sensitiveValues) all(v any) {
	switch v := v.(type) {
	case string:
		if v != "" {
			s[strings.ToLower(v)] = true
		}
	case json.Number:
		s[v.String()] = true
	case float64:
		s[strconv.FormatFloat(v, 'f', -1, 64)] = true
	case map[string]any:
		for _, below := range v {
			s.all(below)
		}
	case []any:
		for _, below := range v {
			s.all(below)
		}
	}
}
