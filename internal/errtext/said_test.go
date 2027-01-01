package errtext_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// verb is a verb of a format of package fmt, or an escaped percent sign.
var verb = regexp.MustCompile(`%[-+# 0]*[0-9]*(?:\.[0-9]+)?[a-zA-Z%]`)

// This test reads the code of tfbraid and fails for an error that brings a
// text into a report of which nobody has said that a report may have it.
//
// An argument of an error may be
//   - a Text of this package, such as errtext.Name, which a report does not
//     show;
//   - an error behind %w, which Public finds, or a number behind %d;
//   - what the list "said" has, with the reason why a report may show it.
//
// So whoever adds an error with a name in it is told here to give it as an
// errtext.Name, or to add it to the list if a commit cannot choose it. What
// the test cannot see is an error of a library that is passed on as it is:
// those with a path or a piece of a file are known to Public (briefOf). Nor
// does it follow what is assigned to a variable of the list, or to a field of
// an error after a Brief of the list took it; and it does not look at the
// messages of findings, which are not errors.
func TestErrorsSayOnlyWhatAReportMayHave(t *testing.T) {
	found := map[string][]string{} // by the key of an expression, the places
	for _, top := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(top, func(name string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && (d.Name() == "testdata" || d.Name() == "coordtest"):
				return fs.SkipDir
			case d.IsDir():
				return packageErrors(name, found)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for key, places := range found {
		if !slices.ContainsFunc(said, func(s group) bool { return slices.Contains(s.what, key) }) {
			t.Errorf("%s, in an error at %s: a report would show it. Give it to errtext.Errorf as an errtext.Name, "+
				"or, if no commit can choose it, add it to the list of this test", key, strings.Join(places, ", "))
		}
	}
	for _, s := range said {
		for _, key := range s.what {
			if found[key] == nil {
				t.Errorf("%s is in the list, and no error has it", key)
			}
		}
	}
}

// packageErrors adds to found what the errors of the package in a directory
// say beside fixed text.
func packageErrors(dir string, found map[string][]string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return err
	}
	pkg := strings.TrimPrefix(filepath.ToSlash(dir), "../../")
	set := token.NewFileSet()
	function := "" // that is read
	add := func(what string, at token.Pos) {
		p := set.Position(at)
		key := pkg + ": " + what
		if token.IsIdentifier(what) {
			key = pkg + "." + function + ": " + what
		}
		found[key] = append(found[key], filepath.Base(p.Filename)+":"+strconv.Itoa(p.Line))
	}
	text := func(e ast.Expr) string {
		var b bytes.Buffer
		printer.Fprint(&b, set, e)
		return b.String()
	}
	// own reports what is not fixed in a text of tfbraid's own.
	var own func(e ast.Expr)
	own = func(e ast.Expr) {
		switch e := e.(type) {
		case *ast.BasicLit:
		case *ast.BinaryExpr:
			own(e.X)
			own(e.Y)
		default:
			add(text(e), e.Pos())
		}
	}
	briefs, errs := map[string]bool{}, map[string]token.Pos{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				function = n.Name.Name
				if n.Recv != nil && function == "Brief" && len(n.Recv.List[0].Names) == 1 {
					// Whatever it takes from the error can get into a report.
					self := n.Recv.List[0].Names[0].Name
					ast.Inspect(n.Body, func(in ast.Node) bool {
						if field, ok := in.(*ast.SelectorExpr); ok && text(field.X) == self {
							add("Brief of "+text(n.Recv.List[0].Type)+" with "+field.Sel.Name, field.Pos())
						}
						return true
					})
				}
				if n.Recv != nil && (n.Name.Name == "Error" || n.Name.Name == "Brief") {
					typ := strings.TrimPrefix(text(n.Recv.List[0].Type), "*")
					if n.Name.Name == "Brief" {
						briefs[typ] = true
					} else {
						errs[typ] = n.Pos()
					}
				}
			case *ast.AssignStmt:
				for i, to := range n.Lhs {
					if field, ok := to.(*ast.SelectorExpr); ok && (field.Sel.Name == "what" || field.Sel.Name == "fix") && i < len(n.Rhs) {
						own(n.Rhs[i])
					}
				}
			case *ast.CompositeLit:
				if n.Type == nil || text(n.Type) != "unsupported" {
					break
				}
				for _, e := range n.Elts {
					if _, named := e.(*ast.KeyValueExpr); !named {
						add("unsupported{} without the names of its fields", e.Pos())
					}
					if field, ok := e.(*ast.KeyValueExpr); ok && (text(field.Key) == "what" || text(field.Key) == "fix") {
						own(field.Value)
					}
				}
			case *ast.CallExpr:
				switch call := text(n.Fun); call {
				case "errors.New", "errtext.Own", "errtext.Hide":
					own(n.Args[0])
				case "fmt.Errorf", "errtext.Errorf", "fail": // fail is that of internal/verify
					args := n.Args
					if call == "fail" {
						args = args[2:]
					}
					own(args[0])
					if strings.Contains(text(args[0]), "%[") {
						add("a format that numbers its arguments", args[0].Pos()) // not followed here
					}
					verbs := slices.DeleteFunc(verb.FindAllString(text(args[0]), -1), func(v string) bool { return v == "%%" })
					for i, a := range args[1:] {
						_, fixed := a.(*ast.BasicLit)
						hidden := call != "fmt.Errorf" && regexp.MustCompile(`^errtext\.(Name|Plain|Printed|Reason)\(`).MatchString(text(a))
						if fixed || hidden || i < len(verbs) && (verbs[i] == "%w" || verbs[i] == "%d") {
							continue
						}
						add(text(a), a.Pos())
					}
				}
			}
			return true
		})
	}
	for typ, at := range errs {
		if !briefs[typ] {
			add("the type "+typ+" without a method Brief", at)
		}
	}
	return nil
}

// group is a list of expressions and the reason why a report may show them.
// One is written as "package: expression". A name by itself, such as file, is
// something else in every function, so it is "package.function: name".
type group struct {
	why  string
	what []string
}

var said = []group{
	{"names and values that the caller gave with an option, an argument, or a variable of the environment", []string{
		`cmd/tfbraid.switcher: value`,
		`cmd/tfbraid.parseActor: value`,
		`cmd/tfbraid: *format`,
		`cmd/tfbraid: c.flags.Arg(0)`,
		`cmd/tfbraid: rest[0]`,
		`cmd/tfbraid: rest[1]`,
		`cmd/tfbraid: rest[maxArgs]`,
		`internal/engine.checkArgs: name`,
		`internal/engine.checkArgs: option`,
		`internal/engine.planValues: name`,
		`internal/engine.planValues: planArgs`,
		`internal/engine.OpenIsolated: found`,
		`internal/tx.lossOf: a`,
		`internal/tx.refusedLoss: a`,
		`internal/tx.readKept: file`,
		`internal/tx: k.file`,
		`internal/tx: kept.file`,
		`internal/tx.find: pr`,
		`internal/registry: change.Actor.Kind + ":" + change.Actor.Name`,
		`internal/txrecord.ReadPR: pr`,
	}},
	{"the name of a commit or a branch that the caller gave, and the refs of the clone that it can stand for", []string{
		`internal/config.Load: rev`,
		`internal/config.resolve: rev`,
		`internal/config.Revision: rev`,
		// A Text of this package already: the test does not see what a call returns.
		`internal/config: LookedFor(ctx, dir, rev)`,
		`internal/tx: config.LookedFor(ctx, opt.Dir, opt.Base)`,
		`internal/config.unambiguous: meant`,
		`internal/config.unambiguous: name`,
		`internal/config: refs[0]`,
		`internal/config: strings.Join(refs, " and ")`,
		`internal/config: strings.Join(refs, " or ")`,
		`internal/tx.policyAt: base`,
		`internal/tx: opt.Base`,
	}},
	{"the directory that the caller gave, or one above it: a link on the way is refused", []string{
		`internal/config.hasAt: around`,
		`internal/config.follow: dir`,
		`internal/config.throughALink: link`,
		`internal/tx: cmpOr(opt.Dir, "this directory")`,
		`internal/tx.Reconcile: rootDir`,
		`internal/tx.linkedRoot: rootDir`,
	}},
	{"IDs of transactions and attempts, whose form the stores check (registry.ValidID), and of commits and trees", []string{
		`internal/coord/object.KeyText: key`,
		`internal/coord/sqlite.idText: id`,
		`internal/coord/object: a.ID`,
		`internal/coord/object.look: probeKey`,
		`internal/coord/object.RecordWrites: txID`,
		`internal/coord/object.Transaction: txID`,
		`internal/coord/object.transaction: txID`,
		`internal/coord/sqlite: a.ID`,
		`internal/coord/sqlite: t.ID`,
		`internal/coord/sqlite.Journal: txID`,
		`internal/coord/sqlite.RecordWrites: txID`,
		`internal/coord/sqlite.Transaction: txID`,
		`internal/coord/sqlite.Swap: v`,
		`internal/coord/postgres.idText: id`,
		`internal/coord/postgres: a.ID`,
		`internal/coord/postgres: t.ID`,
		`internal/coord/postgres.AppendEvent: txID`,
		`internal/coord/postgres.Journal: txID`,
		`internal/coord/postgres.RecordWrites: txID`,
		`internal/coord/postgres.Transaction: txID`,
		`internal/coord/postgres.Swap: v`,
		`internal/coord: a.ID`,
		`internal/coord.Transaction: id`,
		`internal/registry.Advance: id`,
		`internal/registry.Extend: id`,
		`internal/registry.LandedAt: id`,
		`internal/registry.TakeOver: id`,
		`internal/registry.against: id`,
		`internal/registry: tx.ID`,
		`internal/tx: a.Base`,
		`internal/tx: a.Head`,
		`internal/tx: e.object`,
		`internal/tx.applyBase: id`,
		`internal/tx.convertedChange: id`,
		`internal/tx.earlier: id`,
		`internal/tx.guardApply: id`,
		`internal/tx.find: id`,
		`internal/tx.findAnywhere: id`,
		`internal/tx.holderOf: id`,
		`internal/tx.keepState: id`,
		`internal/tx.lossOf: id`,
		`internal/tx.noContent: id`,
		`internal/tx.readKept: id`,
		`internal/tx.reboundBy: id`,
		`internal/tx: last.Head`,
		`internal/tx: opt.TxID`,
		`internal/tx: reverted.ID`,
		`internal/tx.checkout: tree`,
		`internal/tx.listTree: tree`,
		`internal/tx: tx.ID`,
		`internal/tx: x.ID`,
		`internal/txrecord.Read: id`,
		`internal/txrecord.record: id`,
	}},
	{"one of a few words of tfbraid, git, or the engine", []string{
		`internal/coord: w.Action`,
		`internal/coord: w.Outcome`,
		`internal/coord: w.RollbackClass`,
		`internal/discover.action: a`,
		`internal/engine: m[1]`,
		`internal/engine.parseVersion: oldest`,
		`internal/engine.parseVersion: v`,
		`internal/registry: old.Status`,
		`internal/registry: reg.Txs[i].Status`,
		`internal/registry.Advance: to`,
		`internal/registry: tx.Actor.Kind`,
		`internal/registry: tx.Kind`,
		`internal/registry: tx.Status`,
		`internal/tx: e.kind`,
		`internal/tx: reverted.Status`,
		`internal/tx.finish: to`,
		`internal/tx: tx.Status`,
		`internal/tx: x.Status`,
		`internal/tx: tx.LeaseUntil.Format(time.RFC3339)`,
	}},
	{"text of tfbraid's own: constants, and variables that only get such text", []string{
		`cmd/tfbraid: strings.Join(given, ", ")`,
		`cmd/tfbraid: c.whereBy`,
		`cmd/tfbraid: config.Coordinators`,
		`cmd/tfbraid: gcscoord.CredentialsVariable`,
		`internal/config.CheckCoordinator: Coordinators`,
		`internal/coord/azblob.Parse: why`,
		`internal/coord/azblob.ask: who`,
		`internal/coord/azblob.cannotReplace: why`,
		`internal/coord/azblob.checkCLI: cliValue`,
		`internal/coord/azblob.checkCLI: cliVariable`,
		`internal/coord/azblob.chosen: clientVariable`,
		`internal/coord/azblob.chosen: cloudVariable`,
		`internal/coord/azblob.chosen: fileVariable`,
		`internal/coord/azblob.chosen: forGitHub`,
		`internal/coord/azblob.chosen: named`,
		`internal/coord/azblob.chosen: secretVariable`,
		`internal/coord/azblob.chosen: tenantVariable`,
		`internal/coord/azblob.findCLI: cliVariable`,
		`internal/coord/azblob.emulator: EmulatorVariable`,
		`internal/coord/azblob.fetch: fileVariable`,
		`internal/coord/azblob.ofMachine: cliValue`,
		`internal/coord/azblob.ofMachine: cliVariable`,
		`internal/coord/azblob.ofMachine: forGitHub`,
		`internal/coord/azblob.ofMachine: tenantVariable`,
		`internal/coord/azblob.token: who`,
		`internal/coord/gcs.emulator: EmulatorVariable`,
		`internal/coord/gcs.noCredentials: what`,
		`internal/coord/gcs.replaceable: why`,
		`internal/coord/object: about.Absent`,
		`internal/coord/object: about.Version`,
		`internal/coord/s3.Refused: code`, // one of badCredentials
		`internal/isolate.KeysFrom: idName`,
		`internal/isolate.KeysFrom: keysPrefix`,
		`internal/isolate: f.By`,
		`internal/tx: f.by`,
		`internal/tx: a.noun`,
		`internal/tx.startNothing: by`,
		`internal/tx.told: by`,                      // a variable, or one of the settings of awsPathSetting
		`internal/tx.commandOutsideOfCheckout: by`,  // one of the settings of awsPathSetting
		`internal/tx.commandOutsideOfCheckout: why`, // a Text: fixed words, and the word of the command as an errtext.Name
		`internal/isolate: strings.Join(missing, ", ")`,
		`cmd/tfbraid.withoutLog: check`,
		`cmd/tfbraid: config.Path`,
		`cmd/tfbraid.status: empty`,
		`internal/config.Load: Path`,
		`internal/config: args[0]`,
		`internal/config.Derive: name`,
		`internal/config.built: name`,
		`internal/config.literal: name`,
		`internal/config.stateInRecord: name`,
		`internal/config: a.name`,
		`internal/config.oneOf: name`,
		`internal/config.set: name`,
		`internal/config.stateObject: name`,
		`internal/config: strings.Join(fields, ", ")`,
		`internal/config: strings.Join(values, ", ")`,
		`internal/config: values[0]`,
		`internal/config.setLFS: want`,
		`internal/config.absolute: what`,
		`internal/coord/sqlite.needs: what`,
		`internal/coord.Check: why`,
		`internal/engine: strings.Join(allowedArgs, ", -")`,
		`internal/registry.Mode: Aggressive`,
		`internal/registry.Mode: Strict`,
		`internal/registry.SwitchMode: now`,
		`internal/state.parse: name`,
		`internal/tx: args[0]`,
		`internal/tx: config.Path`,
		`internal/tx.configuration: convertedConfig`,
		`internal/tx.convertedChange: far`,
		`internal/tx.checkout: fix`,
		`internal/tx.Reconcile: inputHint`,
		`internal/tx.hasStateOf: inputHint`,
		`internal/tx.prepare: inputHint`,
		`internal/tx: place.from`,
		`internal/tx.pass: pointerFix`,
		`internal/tx.Recover: pointerLeft`,
		`internal/tx.pass: pointerLeft`,
		`internal/tx.readsPointer: pointerRead`,
		`internal/tx.policyAt: policyDir`,
		`internal/tx.policyAt: policyFile`,
		`internal/tx: s.name`,
		`internal/tx: side.name`,
		`internal/tx.attempt: sides`,
		`internal/tx.Recover: soFar`,
		`internal/tx.noContent: ways`,
		`internal/tx.checkLineage: what`,
		`internal/tx.ownBackend: why`,
		`internal/tx.supported: why`,
		`internal/tx.wholeWorkTree: pointerInTree`,
		`internal/tx.wholeWorkTree: pointerInTreeFix`,
		`internal/tx: the type otherBackendError without a method Brief`,
		`internal/txrecord.partly: what`,
		`internal/verify.parseRollback: action`,
		`internal/verify: fmt.Sprintf(": touches, entry %d", i+1)`,
		`internal/verify: fmt.Sprintf("rule %d", i+1)`,
		`internal/verify.fail: format`,
		`internal/verify.fields: what`,
		`internal/verify.parseRollback: Reversible`,
		`internal/verify.parseRollback: Lossy`,
		`internal/verify.parseRollback: Irreversible`,
		`internal/verify: strings.Join(known, ", ")`,
	}},
	{"the summary of a diagnostic of HCL, which has the names of the blocks that tfbraid asked for and no others", []string{
		`internal/config: diags[0].Summary`,
	}},
	{"what a Brief takes: words of tfbraid, whether there is a file, a command, and an error that goes through Public", []string{
		`internal/engine: Brief of *Error with Command`,
		`internal/engine: Brief of *Error with Err`,
		`internal/errtext: Brief of *twoTexts with report`,
		`internal/tx: Brief of *filterError with err`,
		`internal/tx: Brief of *filterError with lfs`,
		`internal/tx: Brief of unsupported with file`,
		`internal/tx: Brief of unsupported with fix`,
		`internal/tx: Brief of unsupported with what`,
	}},
	{"one character", []string{
		`internal/footprint.tokenize: c`,
	}},
	{"a Text already, or what Public made", []string{
		`internal/coord/s3: errtext.Public(err)`,
		`internal/coord/s3.Refused: name`,
		`internal/coord/azblob.cannotReplace: what`,
		`internal/coord/azblob.replaceable: name`,
		`internal/coord/azblob: object.KeyText(key)`,
		`internal/coord/gcs: object.KeyText(key)`,
		`internal/coord/s3: object.KeyText(key)`,
		`internal/coord/object: KeyText(key)`,
		`internal/coord/sqlite: idText(a.ID)`,
		`internal/coord/sqlite: idText(t.ID)`,
		`internal/coord/postgres: idText(a.ID)`,
		`internal/coord/postgres: idText(t.ID)`,
		`cmd/tfbraid: errtext.Public(err)`,
		`internal/errtext: Public(a)`,
		`internal/errtext.Errorf: args`,
		`internal/errtext.Errorf: format`,
		`internal/errtext.Errorf: report`,
		`internal/verify: labels[typ]`,
		`internal/verify: shown(other.SameAs)`,
		`internal/verify: shown(r.SameAs)`,
	}},
	{"a report gets what briefOf makes of its methods: the operation, the status, and the reason", []string{
		`internal/coord/azblob: the type failure without a method Brief`,
		`internal/coord/gcs: the type failure without a method Brief`,
	}},
	{"what tfbraid was doing, in its own words, and of the error only the SQLSTATE of the server, five digits and capital letters, or that it took too long", []string{
		`internal/coord/postgres: Brief of *failure with what`,
		`internal/coord/postgres: Brief of *failure with err`,
	}},
	{"the form of an address, the name of a variable, and the names of settings of a service: constants", []string{
		`internal/coord/postgres.: Form`,
		`internal/coord/postgres.found: variable`,
		`internal/coord/postgres: strings.Join(inService, ", ")`,
	}},
	{"its text is fixed, and the error that it wraps is found by Public", []string{
		`internal/tx: the type strangeProvider without a method Brief`,
	}},
	{"the paths of attributes in the policy of the base commit: a reason of recover, and no error of a command", []string{
		`internal/tx.named: attribute`,
	}},
	{"the command show has no report: its errors are in the log alone", []string{
		`internal/txrecord: l.but()`,
	}},
	{"the name of one of four variables, and no value", []string{
		`internal/config.GitSettingsNotInRepository: variable`,
	}},
}
