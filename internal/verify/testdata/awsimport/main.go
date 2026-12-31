// Command awsimport writes internal/verify/testdata/aws-import.json: for
// every resource type that the built-in policy gives a natural key or an
// import ID, what the documentation of the provider hashicorp/aws says about
// importing an object of the type. A test compares the `import_id` of each
// rule with that file, so that no import ID is written from memory.
//
// The documentation is the provider's own, at the version that the schema
// extract is of (aws-schema.json): one page for each resource type in the
// repository of the provider, and the guide that says how an import names
// its Region. The pages are kept in a directory and fetched from GitHub when
// they are not there. Run it from the root of the repository after a change
// of builtin.yaml that gives a type a natural key, and to move to a newer
// provider, after awsschema:
//
//	go run ./internal/verify/testdata/awsimport -dir /tmp/aws-docs > internal/verify/testdata/aws-import.json
//
// It quotes and never guesses. It stops without output if a type has no
// page, or if a page has no section "Import" with an example of
// `terraform import` for the type.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/verify"
)

const (
	repository = "https://raw.githubusercontent.com/hashicorp/terraform-provider-aws/v%s/website/docs/"
	regionPage = "guides/enhanced-region-support.html.markdown"
)

func main() {
	dir := flag.String("dir", "", "directory that keeps the pages of the documentation; a page that is missing is fetched into it")
	schema := flag.String("schema", "internal/verify/testdata/aws-schema.json", "the schema extract, which says the version of the provider")
	flag.Parse()
	out, err := run(*dir, *schema)
	if err != nil {
		fmt.Fprintln(os.Stderr, "awsimport:", err)
		os.Exit(1)
	}
	os.Stdout.Write(out)
}

// entry is what one page says about importing: where it is, the sentence
// that says what the ID is made of, every example of `terraform import`, and
// the values of the example that names the parts of the identity, if the
// page has one.
type entry struct {
	URL string `json:"url"`
	// Alias is the sentence of the page that says that the type is another
	// name for the type that the page documents. The examples then name that
	// type.
	Alias    string            `json:"alias,omitempty"`
	Says     string            `json:"says"`
	Import   []string          `json:"import"`
	Identity map[string]string `json:"identity,omitempty"`
}

func run(dir, schemaFile string) ([]byte, error) {
	if dir == "" {
		return nil, errors.New("name a directory for the pages with -dir")
	}
	policy, err := verify.Builtin()
	if err != nil {
		return nil, err
	}
	version, err := schemaVersion(schemaFile)
	if err != nil {
		return nil, err
	}
	docs := pages{dir: dir, base: fmt.Sprintf(repository, version)}

	guide, url, err := docs.read(regionPage)
	if err != nil {
		return nil, err
	}
	region, err := regionSuffix(guide, url)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "{\n%s,\n%s,\n%s,\n\"region\": %s,\n\"resources\": {\n",
		field("note", "Written by internal/verify/testdata/awsimport. Do not edit: run it again."),
		field("provider", "hashicorp/aws"), field("version", version), line(region))
	var failed []string
	first := true
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		// The policy has the rules of other providers as well.
		if !strings.HasPrefix(typ, "aws_") || len(rule.NaturalKey) == 0 && rule.ImportID == "" {
			continue
		}
		e, err := docs.resource(typ)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", typ, err))
			continue
		}
		if !first {
			buf.WriteString(",\n")
		}
		first = false
		// One type on one line: a change of the policy shows as whole lines.
		fmt.Fprintf(&buf, "%q: %s", typ, line(e))
	}
	buf.WriteString("\n}\n}\n")
	if len(failed) > 0 {
		return nil, fmt.Errorf("the documentation of hashicorp/aws %s does not say how these are imported:\n  %s",
			version, strings.Join(failed, "\n  "))
	}
	return buf.Bytes(), nil
}

func field(name, value string) string { return fmt.Sprintf("%q: %s", name, line(value)) }

// line is a value as JSON on one line, with the characters of the
// documentation as they are: it quotes `@<region>`.
func line(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err) // strings and maps of strings
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func schemaVersion(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var schema struct {
		Provider, Version string
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	if schema.Provider != "hashicorp/aws" || schema.Version == "" {
		return "", fmt.Errorf("%s names no version of hashicorp/aws", file)
	}
	return schema.Version, nil
}

// pages reads the documentation: from the directory, and from the repository
// of the provider what the directory does not have.
type pages struct {
	dir, base string
}

var errNoPage = errors.New("the documentation has no such page")

// read returns a page by its path below website/docs, and its URL.
func (p pages) read(path string) (text, url string, err error) {
	url = p.base + path
	file := filepath.Join(p.dir, filepath.FromSlash(path))
	if data, err := os.ReadFile(file); err == nil {
		return string(data), url, nil
	}
	resp, err := http.Get(url)
	if err != nil {
		return "", url, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", url, errNoPage
	case resp.StatusCode != http.StatusOK:
		return "", url, fmt.Errorf("%s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", url, fmt.Errorf("%s: %w", url, err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", url, err
	}
	return string(data), url, os.WriteFile(file, data, 0o644)
}

// resource returns what the page of a resource type says. A type of the
// older name aws_alb has no page of its own: the page of the aws_lb type
// stands for it, but only if that page says so.
func (p pages) resource(typ string) (entry, error) {
	path := func(t string) string { return "r/" + strings.TrimPrefix(t, "aws_") + ".html.markdown" }
	documented := typ
	text, url, err := p.read(path(typ))
	var alias string
	if errors.Is(err, errNoPage) && strings.HasPrefix(typ, "aws_alb") {
		documented = "aws_lb" + strings.TrimPrefix(typ, "aws_alb")
		if text, url, err = p.read(path(documented)); err == nil {
			if alias = lineWith(text, fmt.Sprintf("`%s` is known as `%s`", typ, documented)); alias == "" {
				return entry{}, fmt.Errorf("it has no page, and the page of %s does not name it", documented)
			}
		}
	}
	if err != nil {
		return entry{}, err
	}
	e, err := importSection(text, documented)
	e.URL, e.Alias = url, alias
	return e, err
}

func lineWith(text, part string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, part) {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

// importSection reads the section "Import" of the page of a type.
func importSection(page, typ string) (entry, error) {
	var e entry
	in, identity, block := false, false, ""
	for _, l := range strings.Split(page, "\n") {
		if strings.HasPrefix(l, "## ") {
			in = strings.TrimSpace(l) == "## Import"
			continue
		}
		if !in {
			continue
		}
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "Using `terraform import`") && e.Says == "":
			e.Says = l
		case strings.HasPrefix(l, "In Terraform ") && strings.Contains(l, " to import ") && block == "":
			// Some pages say what the ID is made of only here.
			block = l
		case strings.HasPrefix(l, "% terraform import "):
			example := strings.TrimPrefix(l, "% ")
			// terraform import <address> <ID>, and the address is of the type.
			if f := strings.Fields(example); len(f) != 4 || !strings.HasPrefix(f[2], typ+".") {
				return e, fmt.Errorf("its page has an example that is not an import of one %s by one ID: %q", typ, example)
			}
			e.Import = append(e.Import, example)
		case l == "identity = {" && e.Identity == nil:
			identity, e.Identity = true, map[string]string{}
		case identity && l == "}":
			identity = false
		case identity:
			name, value, ok := strings.Cut(l, "=")
			if !ok {
				return e, fmt.Errorf("its page has an identity with a line that is not name = value: %q", l)
			}
			e.Identity[unquote(name)] = unquote(value)
		}
	}
	if e.Says == "" {
		e.Says = block
	}
	if e.Says == "" || len(e.Import) == 0 {
		return e, errors.New("its page has no section \"Import\" with an example of `terraform import`")
	}
	return e, nil
}

func unquote(s string) string { return strings.Trim(strings.TrimSpace(s), `"`) }

// regionSuffix quotes the guide: an import ID ends with @ and a Region for
// an object that is not in the Region of the provider.
func regionSuffix(guide, url string) (entry, error) {
	e := entry{URL: url, Says: lineWith(guide, "append `@<region>` to the")}
	for _, l := range strings.Split(guide, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "terraform import ") && strings.Contains(l, "@") {
			e.Import = append(e.Import, l)
		}
	}
	if e.Says == "" || len(e.Import) == 0 {
		return e, errors.New("the guide does not say how an import names its Region")
	}
	return e, nil
}
