package verify

import (
	"errors"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// This file is about objects that others refer to by a name in one place and
// by an ARN in another (DESIGN.md 13.4, "One object, two forms"). The rule of
// such a type says with `arn_name` where its ARN has the name, and the keys
// are then made under the name as well, whichever form a value has.

// arnPattern is the arn_name of a rule. Its form is fixed but for four pieces:
//
//	arn:*:<service>:*:*:<prefix>{name}[<sep><tail>]
//
// or, for an object whose ARN has neither a region nor an account nor a kind, as
// that of a bucket, for one:
//
//	arn:*:<service>:::{name}
//
// The stars are the partition, the region, and the account. The part in
// brackets is one that a value may have behind the name: a star for anything,
// as the version of a function, or question marks for so many letters and
// digits, as the random end of the ARN of a secret.
type arnPattern struct {
	service string
	prefix  string // what kind of object of the service it is, with a ':' or '/' at its end
	sep     string // before the tail; empty without a tail
	bare    bool   // the second form
	random  int    // the length of a tail of question marks; 0 for a star
}

// parseARNName reads a pattern, and refuses what is not of the form.
func parseARNName(s string) (arnPattern, error) {
	var p arnPattern
	bad := func() (arnPattern, error) {
		return arnPattern{}, errtext.Errorf("%q does not say where an ARN has the name; write arn:*:service:*:*:kind/{name}, with a colon or a slash after the kind and, "+
			"behind the name, nothing or one part that can be missing, such as [:*] or [-??????]; or arn:*:service:::{name}, for an ARN without region, account, and kind", errtext.Name(s))
	}
	fields := strings.SplitN(s, ":", 6)
	if len(fields) == 6 && fields[0] == "arn" && fields[1] == "*" && word(fields[2]) && fields[3] == "" && fields[4] == "" && fields[5] == "{name}" {
		return arnPattern{service: fields[2], bare: true}, nil
	}
	if len(fields) != 6 || fields[0] != "arn" || fields[1] != "*" || fields[3] != "*" || fields[4] != "*" {
		return bad()
	}
	prefix, tail, named := strings.Cut(fields[5], "{name}")
	if !named {
		return bad()
	}
	kind := strings.TrimRight(prefix, ":/")
	if !word(fields[2]) || !word(kind) || len(prefix) != len(kind)+1 {
		return bad()
	}
	p.service, p.prefix = fields[2], prefix
	if tail == "" {
		return p, nil
	}
	inner, open := strings.CutPrefix(tail, "[")
	inner, closed := strings.CutSuffix(inner, "]")
	if !open || !closed || len(inner) < 2 || !strings.Contains(":/-", inner[:1]) {
		return bad()
	}
	p.sep = inner[:1]
	switch rest := inner[1:]; {
	case rest == "*":
	case strings.Trim(rest, "?") == "":
		p.random = len(rest)
	default:
		return bad()
	}
	return p, nil
}

// word reports whether s is made of lower-case letters, digits, and hyphens.
func word(s string) bool {
	return s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

// reading is what a value says about the object that it names.
type reading struct {
	// names are the names that the object can have. Where the value does not
	// tell which of two it is, both are here. None means that the value is the
	// ARN of something else.
	names []string
	// arns are the ARNs of the object without what a value may have behind
	// the name, where the value is one with it.
	arns []string
	// whole says that the value is an ARN with region and account. Two such
	// values that differ name two objects, but for what arns has.
	whole bool
}

// alias is how the alias of a KMS key begins, by itself and in its ARN. It
// stands for a key and does not tell which, so it is no other object that
// could keep a key of its own. By itself it is told from a name only where the
// ARN has the name behind a slash: the name of a secret can begin like that.
const alias = "alias/"

// accessPoints are the ends of the names that S3 gives to access points and that
// can stand where a bucket is named. No bucket may have a name that ends so, and
// nothing in one says which bucket it leads to.
var accessPoints = []string{"-s3alias", "--ol-s3", "--xa-s3"}

var errARNForm = errors.New("the value is neither a name nor an ARN that arn_name fits")

// read tells which names a value can stand for. It looks at each byte a few
// times at most. An error means that this cannot be told; it holds no value.
func (p arnPattern) read(value string) (reading, error) {
	if !strings.HasPrefix(value, "arn:") {
		if strings.HasSuffix(p.prefix, "/") && strings.HasPrefix(value, alias) {
			return reading{}, errARNForm
		}
		names, ok := p.short(value)
		if !ok || p.service == "s3" && slices.ContainsFunc(accessPoints, func(end string) bool { return strings.HasSuffix(value, end) }) {
			return reading{}, errARNForm
		}
		return reading{names: names}, nil
	}
	f := strings.SplitN(value, ":", 6)
	// The account of a resource that AWS owns is "aws", and some ARNs have
	// none. Anything else there means that fields were left out, and the rest
	// is not where it seems to be.
	if len(f) != 6 || f[1] == "" || f[2] == "" || f[5] == "" || f[4] != "" && f[4] != "aws" && !isAccount(f[4]) {
		return reading{}, errARNForm
	}
	rest, ours := strings.CutPrefix(f[5], p.prefix)
	switch {
	case f[2] == p.service && strings.HasPrefix(f[5], alias):
		return reading{}, errARNForm
	case f[2] == p.service && p.bare && (f[3] != "" || f[4] != "" || strings.Contains(f[5], "/")):
		// It is of something that leads to the object and does not say to
		// which, such as an access point of a bucket, or of a part of one.
		return reading{}, errARNForm
	case p.service == "s3" && (f[2] == "s3-object-lambda" || f[2] == "s3express" && strings.HasPrefix(f[5], "accesspoint")):
		// An access point again, of a service with a name of its own.
		return reading{}, errARNForm
	case f[2] != p.service || !ours && strings.Contains(f[5], "/"):
		return reading{}, nil // of another kind, such as a runtime of Lambda
	case !ours:
		// Lambda takes an ARN without the kind, too: nothing tells f:live
		// from an object of a kind f.
		return reading{}, errARNForm
	}
	names, ok := p.names(rest)
	if !ok {
		return reading{}, errARNForm
	}
	r := reading{names: names, whole: f[3] != "" && isAccount(f[4])}
	head := value[:len(value)-len(rest)]
	for _, name := range names {
		if head+name != value {
			r.arns = append(r.arns, head+name)
		}
	}
	return r, nil
}

// names takes the part behind the name off, if there is one. Where the name
// itself could end like that, both readings are returned.
func (p arnPattern) names(rest string) ([]string, bool) {
	if p.sep != "" && p.random == 0 {
		name, _, _ := strings.Cut(rest, p.sep)
		rest = name
	}
	if rest == "" || strings.Contains(rest, ":") {
		return nil, false
	}
	out := []string{rest}
	if at := len(rest) - p.random - 1; p.random > 0 && at > 0 && rest[at:at+1] == p.sep && alphanumeric(rest[at+1:]) {
		out = append(out, rest[:at])
	}
	return out, true
}

// short reads a value that is not a whole ARN: a name, or an ARN without its
// first fields, as Lambda takes 123456789012:function:f.
func (p arnPattern) short(value string) ([]string, bool) {
	if !strings.Contains(value, ":") {
		return []string{value}, true
	}
	var out []string
	// The kind stands first, or behind the region, the account, or both.
	rest := value
	for range 3 {
		if behind, ok := strings.CutPrefix(rest, p.prefix); ok {
			if names, ok := p.names(behind); ok {
				out = append(out, names...)
			}
			break
		}
		field, after, more := strings.Cut(rest, ":")
		if !more || !isAccount(field) && !isRegion(field) {
			break
		}
		rest = after
	}
	// A name with what may stand behind it, such as f:live. An account or a
	// region in that place could also be what it seems to be.
	if p.sep == ":" && strings.Count(value, ":") == 1 {
		if name, _, _ := strings.Cut(value, ":"); name != "" && !isAccount(name) && !isRegion(name) {
			out = append(out, name)
		}
	}
	return out, len(out) > 0
}

func isAccount(s string) bool { return len(s) == 12 && strings.Trim(s, "0123456789") == "" }

// isRegion goes by the form, as in us-east-1 and us-gov-west-1.
func isRegion(s string) bool {
	at := strings.LastIndex(s, "-")
	return at > 0 && word(s) && strings.Contains(s[:at], "-") && isDigits(s[at+1:])
}

func isDigits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func alphanumeric(s string) bool {
	return strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") == ""
}
