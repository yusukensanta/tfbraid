package reader041

import (
	"errors"
	"strings"
	"unicode"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// This file is about the import ID of a type (DESIGN.md 13.4): the ID by
// which the engine finds a real object that is in no state. For many types
// it is not the `id` of the object but its name, or several values joined.
// The rule of a type says so with a template, and recover fills it with
// planned values (DESIGN.md 13.7).

// part is a piece of a template: text as it is, or the path of an attribute
// whose value stands there.
type part struct {
	text, attribute string
}

// template splits an import ID template into its parts. The braces have one
// meaning only, so a brace that opens no placeholder or closes none is an
// error, and so is a template without a placeholder: it would give every
// object of the type the same ID, which is what a forgotten pair of braces
// looks like.
func template(s string) ([]part, error) {
	if s == "" {
		return nil, errors.New("is empty; write a template such as \"{name}\", or leave the field out")
	}
	var parts []part
	placeholders := 0
	for rest := s; rest != ""; {
		open := strings.IndexAny(rest, "{}")
		if open < 0 {
			open = len(rest)
		}
		text := rest[:open]
		if text != "" {
			if strings.ContainsFunc(text, unicode.IsControl) {
				return nil, errors.New("holds a control character")
			}
			parts = append(parts, part{text: text})
		}
		if rest = rest[open:]; rest == "" {
			break
		}
		if strings.HasSuffix(text, "$") {
			// As an expression of the configuration language is written. It
			// would give the ID a dollar sign that nobody meant.
			return nil, errtext.Errorf("%q has a dollar sign before a brace; an attribute is written as {name}", errtext.Name(s))
		}
		if rest[0] == '}' {
			return nil, errtext.Errorf("%q has a closing brace that closes nothing; an attribute is written as {name}", errtext.Name(s))
		}
		end := strings.IndexAny(rest[1:], "{}")
		if end < 0 || rest[1+end] == '{' {
			return nil, errtext.Errorf("%q has an opening brace that is not closed; an attribute is written as {name}", errtext.Name(s))
		}
		attribute := rest[1 : 1+end]
		switch {
		case attribute == "":
			return nil, errtext.Errorf("%q has an empty placeholder; write the path of an attribute between the braces, as in {name}", errtext.Name(s))
		case !attributePath.MatchString(attribute):
			return nil, errtext.Errorf("%q: %q is not an attribute path, such as name or vpc_config.0.vpc_id", errtext.Name(s), errtext.Name(attribute))
		}
		parts = append(parts, part{attribute: attribute})
		placeholders++
		rest = rest[2+end:]
	}
	if placeholders == 0 {
		return nil, errtext.Errorf("%q names no attribute, so every object of the type would have this ID; an attribute is written as {name}", errtext.Name(s))
	}
	return parts, nil
}
