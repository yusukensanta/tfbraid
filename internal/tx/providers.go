package tx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about the providers that a state needs and the configuration
// at hand does not use (DESIGN.md 13.7, "Providers of the state"): a pull
// request that is applied and not merged brought them, or the change removes
// the last resource of one. A state names a provider and no version.

// A selection is a lock file of the providers to take a version from.
type selection struct {
	from string // where it is from, for the log
	lock []byte
}

// selections are where private looks for the version of a provider that only
// the state needs. The lock file of the workspace itself comes before all of
// them; without any, init takes the newest version.
type selections struct {
	side   string // which workspace it is, for the log
	others []selection
	logf   func(string, ...any)
}

// lockAt returns the lock file of the providers that a commit or tree has for
// the root module, or nil if it has none. A lock file that is no regular file
// counts as none: stagedRoot refuses the side that has it.
func lockAt(ctx context.Context, repo, tree, rootDir string) ([]byte, error) {
	name := path.Join(filepath.ToSlash(rootDir), lockFile)
	out, err := git(ctx, repo, "ls-tree", "-z", "--full-tree", tree, "--", name)
	if err != nil {
		return nil, err
	}
	// <mode> SP <type> SP <object> TAB <path>
	meta, _, _ := strings.Cut(out, "\t")
	fields := strings.Fields(meta)
	if len(fields) != 3 || fields[0] != "100644" && fields[0] != "100755" {
		return nil, nil
	}
	text, err := git(ctx, repo, "cat-file", "blob", fields[2])
	return []byte(text), err
}

// sharedSelection is the lock file in the directory of the user, where init
// ran on the shared state.
func sharedSelection(dir string) (selection, error) {
	data, err := os.ReadFile(filepath.Join(dir, lockFile))
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return selection{"the directory that tfbraid runs in", data}, err
}

// needed returns what state.Providers does, by the addresses that the engine
// uses: OpenTofu takes a provider that a state has from the registry of
// Terraform for the one of the same name in its own registry, unless the
// configuration names the other. Then the lock file has that.
func needed(data []byte, locked []lockedProvider, tofu bool) (map[string][]string, error) {
	providers, err := state.Providers(data)
	if err != nil || !tofu {
		return providers, err
	}
	for _, name := range slices.Collect(maps.Keys(providers)) {
		if rest, ok := strings.CutPrefix(name, "registry.terraform.io/"); ok && !isLocked(locked, name) {
			own := "registry.opentofu.org/" + rest
			providers[own] = append(providers[own], providers[name]...)
			delete(providers, name)
		}
	}
	return providers, nil
}

func isLocked(locked []lockedProvider, name string) bool {
	return slices.ContainsFunc(locked, func(p lockedProvider) bool { return p.address == name })
}

// strangers returns the providers that the state needs and the lock file does
// not have, in order. After init, the lock file has every provider that the
// configuration uses. The built-in provider needs no lock.
func strangers(data []byte, locked []lockedProvider, tofu bool) ([]string, error) {
	providers, err := needed(data, locked, tofu)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if !strings.HasPrefix(name, "terraform.io/builtin/") && !isLocked(locked, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

// strangeObjects returns the addresses of the resource instances in the state
// that belong to the strange providers.
func strangeObjects(data []byte, strange []string, tofu bool) ([]string, error) {
	if len(strange) == 0 {
		return nil, nil
	}
	providers, err := needed(data, nil, tofu)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range strange {
		out = append(out, providers[name]...)
	}
	return out, nil
}

// provide installs the providers that the state in a private workspace needs
// and its configuration does not use, and returns them. dir is the workspace
// as it is to be planned in, with its state in place, and files its
// directory. own is the lock file that the commit has: init takes out of it
// what the configuration does not use, so the versions are put back first.
//
// Without such a provider it runs nothing. With one it runs init again, and
// nothing but init: what it fetches is what the engine fetches in the
// directory of the user, for the same state and in the same way.
func (from selections) provide(ctx context.Context, dir *engine.Dir, files *os.Root, own, data []byte) ([]string, error) {
	lock, err := readIn(files, lockFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	locked, err := parseLock(lock)
	if err != nil {
		return nil, err
	}
	strange, err := strangers(data, locked, dir.Kind == engine.OpenTofu)
	if err != nil || len(strange) == 0 {
		return nil, err
	}
	places := append([]selection{{"the lock file of the commit", own}}, from.others...)
	put := lock
	for _, name := range strange {
		where := "no lock file has it, so init takes the newest version"
		for _, place := range places {
			known, err := parseLock(place.lock)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", place.from, err)
			}
			i := slices.IndexFunc(known, func(p lockedProvider) bool { return p.address == name })
			if i >= 0 && known[i].version != "" {
				put = slices.Concat(put, []byte("\n"), known[i].text, []byte("\n"))
				where = "version " + known[i].version + ", from " + place.from
				break
			}
		}
		if from.logf != nil {
			from.logf("%s: the state has objects of the provider %s, which the configuration does not use: installing it, too (%s)", from.side, name, where)
		}
	}
	if len(put) > len(lock) {
		if err := replaceFile(files, lockFile, put); err != nil {
			return nil, err
		}
	}
	if err := dir.InitProviders(ctx); err != nil && ctx.Err() != nil {
		return nil, err // it was stopped
	} else if err != nil {
		return nil, strangeProvider{"The state has objects of a provider that this configuration does not use, and init could not install it. " +
			"The log of the run names the provider. It must be in the registry or the mirror that the engine is set up to use, " +
			"with the version that a lock file asks for", err}
	}
	// The backend was set up before, and nothing may have changed it.
	return strange, ownBackend(files)
}

// strangeProvider is the error of an engine that could not work with a
// provider which only the state needs. why is in tfbraid's own words.
type strangeProvider struct {
	why string
	err error
}

func (e strangeProvider) Error() string { return e.why + ": " + e.err.Error() }
func (e strangeProvider) Unwrap() error { return e.err }

// explain adds to the error of a plan what a person has to know if the state
// has objects of strange providers: the engine starts each of them without
// settings, since the configuration has no provider block for it. An error
// that is all about places in the configuration is left as it is.
func explain(strange []string, err error) error {
	var failed *engine.Error
	if len(strange) == 0 || !errors.As(err, &failed) ||
		!slices.ContainsFunc(failed.Diagnostics, func(d tfjson.Diagnostic) bool { return d.Range == nil }) {
		return err
	}
	return strangeProvider{"The state has objects of a provider that this configuration does not use, so the engine had to work without a provider block for it. " +
		"If the provider needs settings there, such as a region, no plan can be made. " +
		"Where a pull request that is applied and not merged brought the provider, merge and land that one first. " +
		"Where this change removes the provider, keep its provider block until the last of its resources is gone. " +
		"The log of the run names the provider", err}
}

// wholeStateHeld returns the finding for a change that cannot be planned
// because of a strange provider while transactions of others hold the whole
// state. A change that brings a provider with its settings does hold it, and
// whatever this one turned out to be, it would have to wait for them.
func (opt PlanOptions) wholeStateHeld(reg registry.Registry, command string) (report.Finding, bool) {
	f := report.Finding{
		Code: string(footprint.ExclusiveChange), Blocking: true, Keys: []report.Key{{Key: string(footprint.All), Mode: string(footprint.Write)}},
		Message: "Another transaction holds the whole state. This change could not be planned beside it: the state has objects of a provider " +
			"that this configuration does not use, and the engine could not work with that provider. " +
			"Plan again when the transaction has landed, on a base branch that has its change. What the engine said is in the log of the run.",
	}
	if command == "rollback" || len(opt.repair) > 0 {
		return f, false // it may be the very transaction that is rolled back
	}
	var after []string
	for _, tx := range registry.Expire(reg, opt.now()).Txs {
		ref := report.TxRef{Tx: tx.ID, Status: string(tx.Status), PRRef: tx.PRRef}
		whole := slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All && c.Mode == footprint.Write })
		if tx.Status.Holds() && whole && !opt.own(ref) {
			f.ConflictsWith, after = append(f.ConflictsWith, ref), append(after, tx.ID)
		}
	}
	f.NextActions = []report.Action{{Action: "wait", AfterTx: after}}
	return f, len(after) > 0
}

// settingless returns those of the addresses at which the head plan destroys an
// object of a strange provider that may need settings which nobody has.
//
// The engine configures such a provider with nothing. One that takes its
// region or account from a provider block then looks for the object somewhere
// else: it finds none, and the state loses an object that still exists; or it
// finds another one of the same name, and destroys that. So the destroy goes
// on only if the base has the same provider, and has no settings for it: then
// the object was made without settings, too. To forget an object asks no
// provider for anything.
func settingless(in discover.Input, strange, strangeInBase []string, addresses []string) []string {
	var out []string
	for _, rc := range in.Head.ResourceChanges {
		if rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil || rc.Change.Actions.NoOp() || rc.Change.Actions.Forget() ||
			!slices.Contains(strange, rc.ProviderName) || !slices.Contains(addresses, rc.Address) {
			continue
		}
		if in.Base == nil || slices.Contains(strangeInBase, rc.ProviderName) || hasSettings(in.Base, rc.ProviderName) {
			out = append(out, rc.Address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// hasSettings reports whether the configuration of a plan has a provider
// block with settings for the provider, in any module. A plan without its
// configuration does not say, and counts as one that has.
func hasSettings(plan *tfjson.Plan, provider string) bool {
	if plan.Config == nil {
		return true
	}
	for _, p := range plan.Config.ProviderConfigs {
		if p != nil && p.FullName == provider && len(p.Expressions) > 0 {
			return true
		}
	}
	return false
}

// heldByNone returns the addresses that no transaction of another change
// holds. One that is held is refused, and waited for, by the reservation.
func (opt PlanOptions) heldByNone(reg registry.Registry, addresses []string) ([]string, error) {
	flying, err := inFlight(registry.Expire(reg, opt.now()), reg.Seq)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range addresses {
		holders, err := flying.holders(a)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(holders, func(ref report.TxRef) bool { return !opt.own(ref) }) {
			out = append(out, a)
		}
	}
	return out, nil
}

// settinglessFinding is the finding of a plan that is refused for settingless.
func settinglessFinding(addresses []string) report.Finding {
	return report.Finding{
		Code: "UNSUPPORTED", Blocking: true, Addresses: addresses, NextActions: []report.Action{{Action: "ask_human"}},
		Message: "The plan destroys these resources, and its configuration does not have their provider any more. " +
			"The provider had settings in a provider block, or nothing says whether it had: without them it can look in another region or account, " +
			"where it finds nothing or another object of the same name. Nothing was applied. " +
			"Keep the provider in the configuration, with its provider block, until these resources are destroyed, and remove it in a change after that. " +
			"If the base branch lacks it already, put it back there first.",
	}
}

// notInstalled adds to the error of a plan in the directory of the user that
// init has to run there again, if the state has a provider that the lock file
// there does not have. tfbraid never runs init in that directory.
func notInstalled(shared *engine.Dir, data []byte, err error) error {
	used, readErr := sharedSelection(shared.Path)
	locked, parseErr := parseLock(used.lock)
	strange, stateErr := strangers(data, locked, shared.Kind == engine.OpenTofu)
	if errors.Join(readErr, parseErr, stateErr) != nil || len(strange) == 0 {
		return err
	}
	return strangeProvider{"The state has objects of a provider that is not installed in the directory that tfbraid runs in, " +
		"as when another change brought it since init ran there. Run init there again, then this command", err}
}
