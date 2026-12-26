package main

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

//go:embed api.txt
var apiText string

// effect is one thing that a call does, by the documentation of the API.
type effect struct {
	// Verb is "on" for a change of an object that exists, "name" for a name
	// or a place that at most one object can have, "only" for the one object
	// of its type, and "new" for an object under an ID that AWS chooses.
	Verb string
	Type string
	// Mode is what the effect needs of a claim: Change if the call leaves
	// what other calls add to the object alone, Write if not.
	Mode footprint.Mode
	// Params name the object, or together the place.
	Params []string
	// If names a parameter without which the call does not have the effect.
	If string
}

// operation is what the documentation of AWS says about one action.
type operation struct {
	Path    string // the pattern of the path, for the services that use one
	Reads   bool   // changes nothing
	Effects []effect
}

// api is the mapping from calls to the objects that they change.
type api struct {
	operations map[string]operation
	// kinds has the kind of object at AWS for a resource type that is not the
	// usual one for it, such as aws_lb for aws_alb.
	kinds map[string]string
	// adopts are the types whose create takes over an object that exists.
	adopts map[string]bool
}

func (a api) kind(typ string) string {
	if k, ok := a.kinds[typ]; ok {
		return k
	}
	return typ
}

// parseAPI reads api.txt, which says at its top what it can hold.
func parseAPI(text string) (api, error) {
	a := api{operations: map[string]operation{}, kinds: map[string]string{}, adopts: map[string]bool{}}
	var service string
	var names []string // the actions that the lines below belong to
	for i, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		bad := func(why string) error { return fmt.Errorf("api.txt, line %d: %s: %s", i+1, why, line) }
		switch {
		case line[0] == ' ':
			if len(names) == 0 {
				return a, bad("belongs to no action")
			}
			for _, name := range names {
				op := a.operations[name]
				if !op.read(fields) {
					return a, bad("cannot be read")
				}
				a.operations[name] = op
			}
		case fields[0] == "service":
			service, names = strings.Join(fields[1:], " "), nil
		case fields[0] == "kind":
			for _, typ := range fields[2:] {
				a.kinds[typ] = fields[1]
			}
		case fields[0] == "adopts":
			for _, typ := range fields[1:] {
				a.adopts[typ] = true
			}
		default:
			names = nil
			for _, action := range fields {
				name := service + "/" + action
				if _, twice := a.operations[name]; twice {
					return a, bad(action + " is there twice")
				}
				a.operations[name] = operation{}
				names = append(names, name)
			}
		}
	}
	for name, op := range a.operations {
		if op.Reads == (len(op.Effects) > 0) {
			return a, fmt.Errorf("api.txt: %s must either read or have an effect", name)
		}
	}
	return a, nil
}

// read takes in one line about an action, and reports whether it could.
func (op *operation) read(fields []string) bool {
	e := effect{Verb: fields[0], Mode: footprint.Write}
	if n := len(fields); n > 2 && fields[n-2] == "if" {
		e.If, fields = fields[n-1], fields[:n-2]
	}
	switch {
	case fields[0] == "path" && len(fields) == 2:
		op.Path = fields[1]
		return true
	case fields[0] == "reads" && len(fields) == 1:
		op.Reads = true
		return true
	case fields[0] == "new" && len(fields) == 1:
		// Said, so that an action without any line is a mistake.
	case fields[0] == "on" && len(fields) == 4 && (fields[2] == "c" || fields[2] == "w"):
		e.Type, e.Mode, e.Params = fields[1], footprint.Mode(fields[2]), fields[3:]
	case fields[0] == "only" && len(fields) == 2:
		e.Type = fields[1]
	case fields[0] == "name" && len(fields) >= 3:
		e.Type, e.Params = fields[1], fields[2:]
	default:
		return false
	}
	op.Effects = append(op.Effects, e)
	return true
}

// readsOnly are the beginnings of the names that AWS gives to actions which
// change nothing.
var readsOnly = []string{"Describe", "Get", "Head", "List"}

// lookup returns what is known of an action. ok is false for one that the
// mapping does not know: whether it was predicted cannot be told then.
func (a api) lookup(name string) (op operation, ok bool) {
	if op, ok = a.operations[name]; ok {
		return op, true
	}
	_, action, _ := strings.Cut(name, "/")
	for _, prefix := range readsOnly {
		if strings.HasPrefix(action, prefix) {
			return operation{Reads: true}, true
		}
	}
	return op, false
}
