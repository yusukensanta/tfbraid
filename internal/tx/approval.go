package tx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/regular"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// bound is what an approval covers beside the writes of the plan (DESIGN.md
// 13.2). No plan shows what a provisioner, an external program, or an action
// runs, nor the scripts that they call, so a digest of the plan alone would
// stand for any content that plans alike.
type bound struct {
	// tree is the tree of the head commit: the content of the change, whatever
	// its history. It is empty where the base branch alone supplies what runs,
	// as for the repair of reconcile and for a rollback: the base branch is
	// trusted, and an apply is not stopped because it moved on.
	tree string
	// fetched stands for what init brought into the private workspace of the
	// head and no commit pins (fetchedBy). Empty if there is nothing.
	fetched string
	// converted stands for the files of the head that a filter of git made and
	// whose content no tree fixes (conversions.digest). Empty if there are
	// none, or if no tree is bound.
	converted string
	// lineEnds names the settings by which a checkout writes CR LF, which can
	// change what a script does. Empty if there are none, or if no tree is
	// bound. The files are not bound: the base branch may change them.
	lineEnds string
	// moves are the objects that the plan moves to another address
	// (discover.Result.Moves). A move changes the state, and one that changes
	// nothing else is among no writes: without them, the approval of a plan
	// that only moves would stand for any other move.
	moves []discover.Move
	// rebound are the instances that get another provider configuration, which
	// are among no writes either. Only where no tree is bound: the tree of a
	// change has the configuration that says so.
	rebound []rebinding
	// read are the objects that the new provider found at such instances, and
	// that no plan shows (readObjects): the address, and what was read. For a
	// change as well, since its tree does not say what is there.
	read [][2]string
	// lost are the addresses whose object may stay in another place, as
	// PlanOptions.AcceptLoss has them, sorted. The writes are the same with
	// them and without, and whoever approves has to have seen them.
	lost []string
}

// planDigest identifies what a plan would do, and what it would do it with,
// so that an approval can be bound to it. Values enter through a keyed
// digest: without the key, nobody can test a guess of a secret against a
// published digest (DESIGN.md 13.2, 13.10).
//
// A plan that binds nothing more has the digest of its writes alone, as every
// plan had up to v0.2.5, and a plan that moves nothing has the digest that it
// had before moves were bound.
func planDigest(key []byte, writes []discover.Write, more bound) string {
	sum := sha256.New()
	for _, w := range writes {
		values := hmac.New(sha256.New, key)
		json.NewEncoder(values).Encode([]any{w.Change.After, w.Change.AfterUnknown})
		json.NewEncoder(sum).Encode([]any{w.Address, w.Deposed, w.Action, w.Changed, hex.EncodeToString(values.Sum(nil))})
	}
	// A write is a list of five, so these are no writes: a move is a list of
	// three, another provider one of four, an object that was read one of three, and the
	// others are lists of two.
	for _, m := range more.moves {
		json.NewEncoder(sum).Encode([]string{"move", m.From, m.To})
	}
	for _, r := range more.rebound {
		json.NewEncoder(sum).Encode([]string{"provider", r.address, r.from, r.to})
	}
	for _, r := range more.read {
		json.NewEncoder(sum).Encode([]string{"read", r[0], fetchedDigest(key, r[1])})
	}
	for _, a := range more.lost {
		json.NewEncoder(sum).Encode([]string{"accept-loss", a})
	}
	if more.tree != "" {
		json.NewEncoder(sum).Encode([]string{"tree", more.tree})
	}
	if more.fetched != "" {
		json.NewEncoder(sum).Encode([]string{"fetched", fetchedDigest(key, more.fetched)})
	}
	if more.converted != "" {
		// Keyed: a filter can have decrypted a file.
		json.NewEncoder(sum).Encode([]string{"converted", fetchedDigest(key, more.converted)})
	}
	if more.lineEnds != "" {
		json.NewEncoder(sum).Encode([]string{"line ends", more.lineEnds})
	}
	return "sha256:" + hex.EncodeToString(sum.Sum(nil))
}

// mayApply reports whether the plan p may be applied as the transaction tx, on
// the word that was given: a digest, which is that of the approved plan, or
// auto, which takes whatever the plan is. If not, the report asks for an
// approval of this plan, and nothing is reserved or applied.
//
// It is one question for a change, a rollback, and the repair of reconcile
// that applies the base branch. What differs is what they say (askAgain), and
// when they ask: a change does so before it looks whether anything is left to
// do, since a digest was approved for a plan that did something. A rollback
// with nothing left to do needs nobody's word.
//
// A change that is given no word at all is a question, as the first run of a
// rollback is: the answer has the writes of the plan and the apply that an
// approval of it allows, as the report of a plan has them (approvedBy), and no
// forecast of conflicts. If nothing is left to
// do, there is nothing to approve, and a plan gives no digest for that
// either: the apply ends as one with -auto-approve does, having done nothing.
func (opt ApplyOptions) mayApply(rep *report.Report, m *measured, p *prepared, tx registry.Tx, digest string, auto bool) bool {
	approved := auto || tx.PlanDigest == digest
	if tx.Kind == "change" && digest == "" && !auto && len(tx.Claims) == 0 {
		approved = true
	}
	if len(tx.Claims) == 0 && p.appliedDigest != "" && p.appliedDigest == digest {
		// The pull request is merged, and the plan that was approved is the
		// one that its transaction applied: that nothing is left of it is no
		// change of the plan. Nothing is applied on this approval.
		approved = true
	}
	m.planned(tx, len(p.found.Writes), digest, approved)
	if approved {
		return true
	}
	rep.Result = report.Blocked
	if p.bound.converted != "" {
		opt.logf("the approval covers files that a filter of git made and whose content the commit does not fix (the log names them above): " +
			"another content of one of them makes the plan another one, also if the base branch changed it")
	}
	if p.bound.lineEnds != "" {
		opt.logf("the approval covers that the git configuration here writes CR LF (%s): a plan that was made without that is another one", p.bound.lineEnds)
	}
	if len(p.found.Opaque) > 0 {
		// This report is the plan that an approval is asked for now.
		rep.Findings = append(rep.Findings, opaqueNote(p.found.Opaque, p.unlike))
	}
	asks := report.Action{Action: "reapprove"}
	if tx.Kind == "change" && digest == "" {
		// Nobody approved another plan: this one is what the run was for.
		rep.ApplyCommand = approvedBy(rep.HeadSHA, tx.PlanDigest, p.bound.lost)
		asks.Command = rep.ApplyCommand
	}
	rep.Findings = append(rep.Findings, report.Finding{
		Code: "PLAN_CHANGED", Blocking: true, NextActions: []report.Action{asks}, Message: askAgain(tx.Kind, digest != ""),
	})
	return false
}

// approvedBy is the apply that an approval of a plan allows, as argv: the
// commit that was planned, the digest, and the losses that the plan was told
// to accept, which the digest covers. The report of a plan has it, and so
// does the answer of an apply that was given no approval.
func approvedBy(head, digest string, lost []string) []string {
	command := []string{"tfbraid", "apply", "-head", head, "-digest", digest}
	for _, a := range lost {
		command = append(command, "-accept-loss", a)
	}
	return command
}

// ErrDigestAndAuto is the answer to a digest together with AutoApprove, of an
// apply, a rollback, and a repair alike. The two say different things, one
// plan and whatever the plan is, and neither is taken for the other: nothing
// is planned. A command says it before it opens the coordinator.
var ErrDigestAndAuto = errors.New("-digest and -auto-approve exclude each other: a digest approves one plan, and -auto-approve applies whatever the plan is. Give one of them")

// nothingToApprove takes the question of mayApply back for a repair whose
// plan writes nothing: the differences are gone since reconcile found them,
// so nothing is planned, and there is nothing to approve. rep is the report
// of an apply that ended with its transaction PLANNED. Reconcile asks this
// after the apply, and not mayApply before it, which asks the same of every
// kind: the question stands here beside it, so that what the one adds to a
// report the other takes out.
func nothingToApprove(rep *report.Report) {
	if len(rep.Writes) > 0 {
		return
	}
	rep.Result, rep.Transaction = report.OK, nil
	rep.Findings = slices.DeleteFunc(rep.Findings, func(f report.Finding) bool { return f.Code == "PLAN_CHANGED" })
}

// askAgain says what the plan of a kind of transaction waits for. given says
// that there was a digest, of another plan.
//
// Every text says that nothing was reserved or applied, since whoever reads
// it decides by that what to do next. What differs has a reason. A rollback
// and a repair are run without a digest to get their plan, which is no
// refusal, so they say that apart. So is an apply without a digest, and its
// text names the commit as well: only a change binds its commit, so only its
// texts say what an approval covers beside the digest. And a
// repair says "of it": the run of reconcile that planned it has brought the
// state up to date by then.
func askAgain(kind string, given bool) string {
	switch {
	case kind == "rollback" && !given:
		return "The rollback is planned, and nothing is reserved or applied. Review what it would write, " +
			"then run it again with -digest and the digest of this plan."
	case kind == "rollback":
		return "The plan of the rollback is not the one that was approved. Nothing was reserved or applied. Review it and approve its digest."
	case kind == "repair" && !given:
		return "The repair is planned, and nothing of it is reserved or applied. Review what it would write, " +
			"then run reconcile again with -apply, -digest, and the digest of this plan."
	case kind == "repair":
		return "The plan of the repair is not the one that was approved. Nothing of it was reserved or applied. Review it and approve its digest."
	}
	if !given {
		return "The change is planned, and nothing is reserved or applied: the apply was given no approval. Review what it would write, " +
			"then run the apply again with -head and the commit of this plan, whole, and -digest and its digest: the command of the next action is that apply. " +
			"The approval is of the plan and of its commit together."
	}
	return "The plan is not the one that was approved: what it writes, what it moves to another address, the content of its commit, " +
		"what the filters of git made of its files, what init fetched for it, or the losses that -accept-loss names are not what the digest was made of, or the digest is of a version of tfbraid that did not cover those. " +
		"Nothing was reserved or applied. Review this plan, and approve its commit and its digest together."
}

// approvesACommit reports whether the apply is on the approval of a digest,
// which is the approval of one commit. With AutoApprove nobody approved a
// commit, and whatever the head stands for is applied.
func (opt ApplyOptions) approvesACommit() bool { return opt.Digest != "" && !opt.AutoApprove }

// RefuseHead answers an apply on the approval of a digest whose head is not
// the commit itself, and reports whether it did. A digest is the approval of
// one commit: under a name that can move, such as a branch, HEAD, or the ref
// of a pull request, another commit can stand by now, and its providers and
// external programs would run for the plan, with the credentials of an apply,
// before the digest could say that the plan is another one.
//
// The head has to have the form of a full ID, and git has to resolve it to
// that very ID. The form alone is not enough: in a repository of SHA-1, 64
// hexadecimal digits are a name that a tag or a branch can have, and the ID
// of an annotated tag stands for the commit that the tag points to. The rule
// is config.ExactCommit, here and in the plan.
//
// It reads nothing but the repository, and changes nothing. A command asks
// it before it reads the configuration of the base commit and before it
// opens the coordinator; Apply asks it first of all; and the plan asks once
// more where it resolves the head for use (exactHead), which is the answer
// that counts. A head that git cannot resolve is left to the plan, which
// ends with the error of git.
func (opt ApplyOptions) RefuseHead(ctx context.Context) (out report.Report, _ bool) {
	defer finish(&out, opt.Log)
	if !opt.approvesACommit() {
		return report.Report{}, false
	}
	refused := !config.WholeID(opt.Head)
	if refused {
		// What was given, for whoever looks into it: in the log, as text.
		opt.logf("the head of an apply with -digest has to be the whole ID of a commit, and %q is none", opt.Head)
	} else if _, err := config.Locate(ctx, opt.Dir); err != nil {
		// Git is not asked for a commit there. Whatever comes next ends with
		// this error.
		return report.Report{}, false
	} else if resolved, exact, err := config.ExactCommit(ctx, opt.Dir, opt.Head); err == nil && !exact {
		refused = true
		opt.logf("the head of an apply with -digest has to be the ID of a commit, and git resolves %s to another object, the commit %s: "+
			"it is the name of a tag or a branch, or the ID of an annotated tag", opt.Head, cmpOr(resolved, "of one of several refs of that name"))
	}
	if !refused {
		return report.Report{}, false
	}
	rep := report.New("apply", opt.now())
	rep.Result, rep.Findings = report.Blocked, []report.Finding{unnamedCommit()}
	return rep, true
}

// unnamedCommit is the finding of an apply that RefuseHead answers. It does
// not repeat what was given, and names no commit: the one that the name
// stands for now is exactly what must not be taken for the approved one.
func unnamedCommit() report.Finding {
	return report.Finding{
		Code: "PLAN_CHANGED", Blocking: true, NextActions: []report.Action{{Action: "reapprove"}},
		Message: "An approval is of a plan and of the commit that it was made of, and the head of this apply is not given as that commit: " +
			"it is a branch, a tag, or another name, which can stand for another commit by now, or an ID that is not written out, " +
			"or the ID of something that is no commit. Nothing was planned, and nothing of the change ran. " +
			"Give -head the ID of the commit of the approved plan, whole: the report of the plan has it as head_sha, " +
			"and the comment of the plan shows it beside the digest. -auto-approve, which approves no plan, takes any name.",
	}
}

// opaqueNote is the note of a plan whose apply runs what the plan does not
// show. It blocks nothing: it tells whoever approves the plan that the commit
// has to be read, too.
//
// unlike says that filters of git changed files of the commit, so that reading
// it is not enough either.
func opaqueNote(addresses []string, unlike bool) report.Finding {
	note := report.Finding{
		Code: "OPAQUE_EFFECT", Addresses: addresses,
		Message: "Applying this change runs code whose effect no plan shows: a provisioner, an external program, or an action of a provider, " +
			"at these resources. The plan lists what the state will have there, and not what that code does. " +
			"An approval of this plan is an approval of the commit that it was made of, as it is: read what it runs.",
	}
	if unlike {
		note.Message += " The commit does not show every file as it is: filters of git, such as Git LFS, changed some, and the log of this run names them. " +
			"What they are now is part of the approval."
	}
	return note
}

// fetchedSet is what init fetched: the digest of all of it (fetchedBy), and
// what was selected, by name, for the log of an apply.
type fetchedSet struct {
	digest    string
	providers [][2]string // address and version
	modules   []fetchedModule
}

// fetchedModule is a module that init downloaded, as the manifest of the
// engine has it. The source can hold a credential.
type fetchedModule struct{ Key, Source, Version, Dir string }

// fetchedBy returns what init brought into the private workspace in root
// that the commits of the plan do not pin, by name, and a digest of it, which
// is "" if there is nothing:
//
//   - the selection of providers: the address and the version of each, as
//     the lock file has them after init. The hashes of the lock file are left
//     out: which of them init records depends on the platform and on where
//     the provider came from. Where a commit has the lock file, the engine
//     checks them itself;
//   - the modules that init downloaded: for each, what the manifest of the
//     engine says of it (the call, the source, the version) and every file of
//     the package that was downloaded, with its path, whether it can be run,
//     and its content, and every link with its target. What git keeps for
//     itself (.git) is left out: it differs from one download to the next. A
//     module at a local path is in the commit, or on the runner.
//
// So a provider that is released, or a branch or tag of a module that moves,
// between an approval and its apply makes the plan another one.
func fetchedBy(root string) (set fetchedSet, err error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return set, err
	}
	defer dir.Close()
	sum, items := sha256.New(), 0
	add := func(item ...string) {
		json.NewEncoder(sum).Encode(item)
		items++
	}

	if set.providers, err = lockedProviders(dir); err != nil {
		return set, err
	}
	for _, p := range set.providers {
		add("provider", p[0], p[1])
	}

	const modules = dataDir + "/modules"
	var manifest struct{ Modules []fetchedModule }
	switch data, err := regular.Read(dir, modules+"/modules.json"); {
	case errors.Is(err, fs.ErrNotExist): // no module calls
	case err != nil:
		return set, err
	default:
		if err := json.Unmarshal(data, &manifest); err != nil {
			return set, fmt.Errorf("decode modules.json: %w", err)
		}
	}
	slices.SortFunc(manifest.Modules, func(a, b fetchedModule) int { return strings.Compare(a.Key, b.Key) })
	var packages []string
	for _, m := range manifest.Modules {
		at := path.Clean(filepath.ToSlash(m.Dir))
		rest, downloaded := strings.CutPrefix(at, modules+"/")
		if !downloaded {
			continue
		}
		add("module", m.Key, m.Source, m.Version, at)
		set.modules = append(set.modules, m)
		// A call can name a directory of a package; the package is one
		// download, and its other directories are within reach.
		name, _, _ := strings.Cut(rest, "/")
		packages = append(packages, modules+"/"+name)
	}
	slices.Sort(packages)
	for _, pkg := range slices.Compact(packages) {
		err := fs.WalkDir(dir.FS(), pkg, func(name string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.Name() == ".git" && d.IsDir():
				return fs.SkipDir
			case d.Name() == ".git" || d.IsDir():
			case d.Type()&fs.ModeSymlink != 0:
				target, err := dir.Readlink(name)
				if err != nil {
					return err
				}
				add("link", name, target)
			case d.Type().IsRegular():
				info, err := d.Info()
				if err != nil {
					return err
				}
				content, err := digestIn(dir, name)
				if err != nil {
					return err
				}
				add("file", name, fmt.Sprint(info.Mode()&0o100 != 0), content)
			default:
				add("other", name)
			}
			return nil
		})
		if err != nil {
			return set, errtext.Errorf("read the module that init downloaded to %s: %w", errtext.Name(pkg), err)
		}
	}
	if items > 0 {
		set.digest = hex.EncodeToString(sum.Sum(nil))
	}
	return set, nil
}

// lockedProvider is one entry of a lock file, with the block as it is there.
type lockedProvider struct {
	address, version string
	text             []byte
}

// lockedProviders returns the address and the version of each provider in
// the lock file of the root module, sorted. Without a lock file there are
// none: the built-in provider needs no lock.
func lockedProviders(dir *os.Root) ([][2]string, error) {
	src, err := regular.Read(dir, lockFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	locked, err := parseLock(src)
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for _, p := range locked {
		out = append(out, [2]string{p.address, p.version})
	}
	slices.SortFunc(out, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	return out, nil
}

// parseLock returns the entries of a lock file of the providers.
func parseLock(src []byte) ([]lockedProvider, error) {
	file, diags := hclsyntax.ParseConfig(src, lockFile, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, fmt.Errorf("read the lock file of the providers: %w", diags)
	}
	var out []lockedProvider
	for _, b := range file.Body.(*hclsyntax.Body).Blocks {
		if b.Type != "provider" || len(b.Labels) != 1 {
			continue
		}
		version := ""
		if attr := b.Body.Attributes["version"]; attr != nil {
			if v, diags := attr.Expr.Value(nil); !diags.HasErrors() && v.IsKnown() && !v.IsNull() && v.Type() == cty.String {
				version = v.AsString()
			}
		}
		out = append(out, lockedProvider{b.Labels[0], version, b.Range().SliceBytes(src)})
	}
	return out, nil
}

func digestIn(dir *os.Root, name string) (string, error) {
	f, err := regular.Open(dir, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
