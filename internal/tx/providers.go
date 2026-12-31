package tx

import (
	"cmp"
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
	"github.com/yusukensanta/tfbraid/internal/regular"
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

// inRegistry returns the address by which the engine looks for a provider
// that a state names. OpenTofu takes one from the registry of Terraform for
// the one of the same name in its own registry, unless the configuration names
// the other, which uses says.
func inRegistry(name string, tofu bool, uses func(string) bool) string {
	if rest, ok := strings.CutPrefix(name, "registry.terraform.io/"); ok && tofu && !uses(name) {
		return "registry.opentofu.org/" + rest
	}
	return name
}

func builtIn(source string) bool { return strings.HasPrefix(source, "terraform.io/builtin/") }

func isLocked(locked []lockedProvider, name string) bool {
	return slices.ContainsFunc(locked, func(p lockedProvider) bool { return p.address == name })
}

// strangers returns the providers that the state needs and the lock file does
// not have, in order. After init, the lock file has every provider that the
// configuration uses. The built-in provider needs no lock.
func strangers(data []byte, locked []lockedProvider, tofu bool) ([]string, error) {
	_, sources, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range sources {
		name = inRegistry(name, tofu, func(n string) bool { return isLocked(locked, n) })
		if !builtIn(name) && !isLocked(locked, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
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
	lock, err := regular.Read(files, lockFile)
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
// because of a strange provider while transactions hold the whole state. A
// change that brings a provider with its settings does hold it, and whatever
// this one turned out to be, it would have to wait for them.
//
// The holders are those of others, which are waited for, and one of the pull
// request that asks if it is QUARANTINED: that one is recovered, and not
// waited for, as in a conflict (refusedBy). Without it the plan would end
// with the error of the engine and nothing to do next, while a transaction
// that only recover ends is in the way. A holder of the pull request that
// moves is none: it ends with the merge, and the error says what there is
// to do.
func (opt PlanOptions) wholeStateHeld(reg registry.Registry, command string) (report.Finding, bool) {
	f := report.Finding{
		Code: string(footprint.ExclusiveChange), Blocking: true, Keys: []report.Key{{Key: string(footprint.All), Mode: string(footprint.Write)}},
		Message: "Another transaction holds the whole state. This change could not be planned beside it: the state has objects of a provider " +
			"that this configuration does not use, and the engine could not work with that provider. ",
	}
	if command == "rollback" || len(opt.repair) > 0 {
		return f, false // it may be the very transaction that is rolled back
	}
	others := false
	for _, tx := range registry.Expire(reg, opt.now()).Txs {
		ref := report.TxRef{Tx: tx.ID, Status: string(tx.Status), PRRef: tx.PRRef}
		whole := slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All && c.Mode == footprint.Write })
		if tx.Status.Holds() && whole && (!opt.own(ref) || tx.Status == registry.Quarantined) {
			f.ConflictsWith = append(f.ConflictsWith, ref)
			others = others || !opt.own(ref)
		}
	}
	if others {
		f.Message += "Plan again when the transaction has landed, on a base branch that has its change. "
	}
	f.Message += "What the engine said is in the log of the run."
	f.NextActions = afterHolders(f.ConflictsWith, opt.own, nil)
	f.Message += holdsAfterRecover(f.ConflictsWith, opt.own)
	waitFrom(&f, reg)
	return f, len(f.ConflictsWith) > 0
}

// providerSettings reports whether the configuration of a plan has settings for
// the provider that the engine uses for the object at an address: the one of
// the resource, if the configuration has the resource, which has says, and
// else the one that the state names (made). The plan has its configuration
// (planAndShow).
//
// A module without a block for the provider inherits that of the nearest
// module above it which has one, by the source of the provider: the local name
// can be another there. The plan does not resolve that in each case. It names
// an entry of the module itself, without settings, where a module in between
// does not name the provider in required_providers. An alias is not inherited.
func providerSettings(plan *tfjson.Plan, address string, made state.Provider, tofu bool) (settings, has bool, err error) {
	_, settings, has, err = providerOf(plan, address, made, tofu)
	return settings, has, err
}

// settingsOf is providerSettings with the provider that the configuration
// resolves to, where it says so (discover.Config.Provider): the plan does not
// name the block for a module below one that does not name the provider. Where
// the configuration does not say it, it is what the plan says (byPlan).
func settingsOf(plan *tfjson.Plan, cfg discover.Config, address string, byPlan, tofu bool) bool {
	p, has, known := cfg.Provider(address, tofu)
	if !has || !known {
		return byPlan
	}
	for _, c := range plan.Config.ProviderConfigs {
		if hasSettings(c) && c.FullName == p.Source && c.Alias == p.Alias && c.ModuleAddress == p.Module {
			return true
		}
	}
	return false
}

// sourceIn is inRegistry for the configuration of a plan.
func sourceIn(plan *tfjson.Plan, source string, tofu bool) string {
	return inRegistry(source, tofu, func(name string) bool {
		for _, c := range plan.Config.ProviderConfigs {
			if c != nil && c.FullName == name {
				return true
			}
		}
		return false
	})
}

// providerOf is providerSettings, and returns the provider configuration as
// well: the one with the settings, and without any the one that the plan names
// for the resource.
func providerOf(plan *tfjson.Plan, address string, made state.Provider, tofu bool) (_ state.Provider, settings, has bool, err error) {
	resource, err := configured(plan.Config.RootModule, address)
	if err != nil {
		return made, false, false, err
	}
	configs := slices.DeleteFunc(slices.Collect(maps.Values(plan.Config.ProviderConfigs)), func(c *tfjson.ProviderConfig) bool { return c == nil })
	used := made
	used.Source = sourceIn(plan, made.Source, tofu)
	if resource != nil {
		if c := plan.Config.ProviderConfigs[resource.ProviderConfigKey]; c != nil {
			used = state.Provider{Source: c.FullName, Alias: c.Alias, Module: c.ModuleAddress}
		}
	}
	named := used
	for {
		if slices.ContainsFunc(configs, func(c *tfjson.ProviderConfig) bool {
			return hasSettings(c) && c.FullName == used.Source && c.Alias == used.Alias && c.ModuleAddress == used.Module
		}) {
			return used, true, resource != nil, nil
		}
		if used.Alias != "" || used.Module == "" {
			return named, false, resource != nil, nil
		}
		used.Module = used.Module[:max(0, strings.LastIndex(used.Module, ".module."))]
	}
}

// configured returns the resource that a configuration has for the address of
// an instance, or nil.
func configured(module *tfjson.ConfigModule, address string) (*tfjson.ConfigResource, error) {
	names, err := footprint.SplitAddress(address)
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return strings.HasPrefix(n, "[") })
	for ; module != nil && len(names) > 2 && names[0] == "module"; names = names[2:] {
		call := module.ModuleCalls[names[1]]
		if call == nil {
			return nil, nil
		}
		module = call.Module
	}
	if module == nil || len(names) != 2 {
		return nil, nil
	}
	for _, r := range module.Resources {
		if r.Mode == tfjson.ManagedResourceMode && r.Type == names[0] && r.Name == names[1] {
			return r, nil
		}
	}
	return nil, nil
}

// otherProvider reports whether the configuration of a plan may have another
// provider for a resource than the state names (made). A module that takes its
// provider from above can have an entry of its own without settings, which does
// not say from where: that counts as another. A resource that the
// configuration does not have is asked with the provider of the state.
func otherProvider(plan *tfjson.Plan, address string, made state.Provider, tofu bool) (bool, error) {
	resource, err := configured(plan.Config.RootModule, address)
	if err != nil || resource == nil {
		return false, err
	}
	// Which instance of a provider with for_each it is, no plan says.
	c := plan.Config.ProviderConfigs[resource.ProviderConfigKey]
	if c == nil || c.ModuleAddress != "" && !hasSettings(c) {
		return !builtIn(made.Source), nil
	}
	source := inRegistry(made.Source, tofu, func(name string) bool { return c.FullName == name })
	return c.FullName != source || c.Alias != made.Alias || c.ModuleAddress != made.Module || made.Key != "", nil
}

func hasSettings(c *tfjson.ProviderConfig) bool { return c != nil && len(c.Expressions) > 0 }

// settingless returns those of the addresses at which the head plan destroys
// an object with a provider that has no settings any more, or of which nobody
// knows whether it needs some.
//
// The engine configures such a provider with nothing. One that takes its
// region or account from a provider block then looks for the object somewhere
// else: it finds none, and the state loses an object that still exists; or it
// finds another one of the same name, and destroys that. So nothing is
// destroyed
//   - where the base has settings in the provider configuration of the
//     object, and the head has none in the one that it would destroy with;
//   - with a provider that the head does not use at all (strange), unless the
//     base uses it and has no settings for it in any place.
//
// A provider that has a block in neither goes by the environment, before and
// after. To forget an object asks no provider for anything.
func settingless(in discover.Input, data []byte, tofu bool, strange, strangeInBase, addresses []string) ([]string, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rc := range in.Head.ResourceChanges {
		if rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil || !slices.Contains(rc.Change.Actions, tfjson.ActionDelete) ||
			builtIn(rc.ProviderName) || !slices.Contains(addresses, rc.Address) {
			continue
		}
		lost := slices.Contains(strange, rc.ProviderName) &&
			(in.Base == nil || slices.Contains(strangeInBase, rc.ProviderName) || anySettings(in.Base, rc.ProviderName))
		if in.Base != nil && !lost {
			was := made[cmp.Or(rc.PreviousAddress, rc.Address)]
			// The base has a moved object where it was.
			at := cmp.Or(rc.PreviousAddress, rc.Address)
			before, _, err := providerSettings(in.Base, at, was, tofu)
			if err != nil {
				return nil, err
			}
			after, _, err := providerSettings(in.Head, rc.Address, was, tofu)
			if err != nil {
				return nil, err
			}
			// Asked in both ways, and either is enough to refuse: a mistake
			// of the one does not open what the other keeps shut.
			lost = before && !after || settingsOf(in.Base, in.BaseConfig, at, before, tofu) && !settingsOf(in.Head, in.HeadConfig, rc.Address, after, tofu)
		}
		if lost {
			out = append(out, rc.Address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// anySettings reports whether the configuration of a plan has a provider
// block with settings for the provider, in any module and under any alias.
func anySettings(plan *tfjson.Plan, provider string) bool {
	for _, c := range plan.Config.ProviderConfigs {
		if hasSettings(c) && c.FullName == provider {
			return true
		}
	}
	return false
}

// notBelieved returns the addresses of the objects in the state that the
// configuration of the plan does not have, and whose provider has no settings
// there. What such a provider says of an object says nothing: it can have
// looked in another region or account. An object that the plan moves is not one
// of them: it is where the configuration has it now.
func notBelieved(plan *tfjson.Plan, data []byte, tofu bool) ([]string, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	for _, rc := range slices.Concat(plan.ResourceChanges, plan.ResourceDrift) {
		if rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address {
			delete(made, rc.PreviousAddress)
		}
	}
	var out []string
	for _, address := range slices.Sorted(maps.Keys(made)) {
		settings, has, err := providerSettings(plan, address, made[address], tofu)
		if err != nil {
			return nil, err
		}
		if !has && !builtIn(made[address].Source) && !settings {
			out = append(out, address)
		}
	}
	return out, nil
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
		Message: "The plan destroys these resources with a provider that has no settings in the configuration of the change. " +
			"It had settings in a provider block before, or nothing says whether it had: without them it can look in another region or account, " +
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
