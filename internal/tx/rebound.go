package tx

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about resources that a change gives another provider
// configuration, such as another alias (DESIGN.md 13.1, "Another provider").
// No plan of an engine shows that. The instances are targets of the plan that
// is applied, so that they are read through the new provider, and a commit
// takes them with the name that the engine wrote (discover.Result.Touched).

// rebinding is an instance that gets another provider configuration: address
// is where the head has it, from is the provider that the state names, and to
// the one that the configuration of the head resolves to, which is without the
// key of a provider with for_each.
type rebinding struct{ address, from, to string }

func reboundAddresses(list []rebinding) []string {
	var out []string
	for _, r := range list {
		out = append(out, r.address)
	}
	return out
}

// rebound returns the instances in the state data that the change gives another
// provider configuration, sorted by address: those of each resource for which
// base and head resolve to different ones, unless the state has the one of the
// head already. A resource that the base does not have goes by the state alone.
//
// A difference that the base has as well is not of this change, and is left
// alone, with two exceptions. An earlier attempt of the transaction gave the
// resource that provider (before), and the change does not want it any more. Or
// a repair is to apply the base to every instance of the resource (repair): it
// writes the name then, and its approval has to say so.
//
// Where the configuration does not tell the provider of a resource, as with
// JSON syntax, and the change chooses another one in any place, the resource
// counts, whatever the plan says: reading it once more does no harm.
//
// The configuration names the alias of a provider with for_each, and its
// instance by an expression. Where the state has one, discover.ProviderKeys
// says whether the change can alter which it is.
func rebound(in discover.Input, data []byte, tofu bool, before, repair []string) ([]rebinding, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	inBase := map[string]string{} // where the base has an object of the state
	for to, from := range origins(in.Base) {
		inBase[from] = to
	}
	earlier, repaired := setOf(before), setOf(repair)
	unread := discover.ProvidersDiffer(in)
	base, head := resolver{plan: in.Base, cfg: in.BaseConfig, tofu: tofu}, resolver{plan: in.Head, cfg: in.HeadConfig, tofu: tofu}
	var out, keyed []rebinding
	pending := map[string][]rebinding{} // by resource, what the base differs in as well
	ours, loose := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	for _, rc := range in.Head.ResourceChanges {
		was := cmp.Or(rc.PreviousAddress, rc.Address)
		from, inState := made[was]
		if rc.Mode != tfjson.ManagedResourceMode || !inState || seen[rc.Address] {
			continue
		}
		seen[rc.Address] = true
		to, has, known, err := head.of(rc.Address, from)
		if err != nil {
			return nil, err
		}
		if !has || builtIn(to.Source) && builtIn(from.Source) {
			continue // the configuration does not have it, or it cannot differ
		}
		old, had, knownBefore, err := base.of(cmp.Or(inBase[was], was), from)
		if err != nil {
			return nil, err
		}
		r := rebinding{rc.Address, from.String(), state.Provider{Module: to.Module, Source: to.Source, Alias: to.Alias}.String()}
		resource := resourceOf(rc.Address)
		ours[resource] = ours[resource] || earlier[rc.Address]
		loose[resource] = loose[resource] || !repaired[rc.Address]
		named := discover.Provider{Module: from.Module, Source: head.source(from.Source), Alias: from.Alias, ForEach: from.Key != ""}
		switch {
		case unread && (!known || had && !knownBefore):
			// The change chooses a provider in some place, and nothing says
			// whether it is this one's: it is read, and the engine says.
			out = append(out, r)
		case named != to && (!had || old != to):
			out = append(out, r)
		case named != to:
			pending[resource] = append(pending[resource], r)
		case to.ForEach && ours[resource]:
			out = append(out, r) // the key can be of that attempt
		case to.ForEach:
			keyed = append(keyed, r)
		}
	}
	for resource, list := range pending {
		if ours[resource] || !loose[resource] {
			out = append(out, list...)
		}
	}
	differ, err := discover.ProviderKeys(in, reboundAddresses(keyed))
	if err != nil {
		return nil, err
	}
	other := setOf(differ)
	for _, r := range keyed {
		if other[r.address] {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b rebinding) int { return strings.Compare(a.address, b.address) })
	return out, nil
}

func setOf(list []string) map[string]bool {
	out := map[string]bool{}
	for _, a := range list {
		out[a] = true
	}
	return out
}

// resolver finds the provider that one side of a change has for a resource.
type resolver struct {
	plan *tfjson.Plan // nil if the side has no such root module
	cfg  discover.Config
	tofu bool
}

// of returns the provider configuration of a resource, and whether the side has
// the resource. What the configuration does not tell, as in JSON syntax, is
// read from the plan (providerOf). made is the provider that the state names.
// known is false then.
func (r resolver) of(address string, made state.Provider) (_ discover.Provider, has, known bool, err error) {
	if r.plan == nil {
		return discover.Provider{}, false, true, nil
	}
	if p, has, known := r.cfg.Provider(address, r.tofu); known {
		return p, has, true, nil
	}
	p, _, has, err := providerOf(r.plan, address, made, r.tofu)
	return discover.Provider{Module: p.Module, Source: p.Source, Alias: p.Alias, ForEach: p.Key != ""}, has, false, err
}

// source is inRegistry for the configuration of the side.
func (r resolver) source(name string) string {
	return inRegistry(name, r.tofu, func(n string) bool { return r.cfg.Requires(n, r.tofu) })
}

// resourceOf returns the address of an instance without its key.
func resourceOf(address string) string {
	names, err := footprint.SplitAddress(address)
	if err != nil || len(names) == 0 || !strings.HasPrefix(names[len(names)-1], "[") {
		return address
	}
	return strings.TrimSuffix(address, names[len(names)-1])
}

// readObjects returns, for each address of rebound without a write at which
// what was read is not what the state has, a digest of what was read. No plan
// shows such an object, and the commit writes it: the digest of the plan has it
// (bound.read), so that an approval is of the object that the new provider
// found. It is not keyed: it leaves this process as part of the digest only,
// which keys it.
//
// private is the state that the plan was made from, with what a repeat of the
// plan read. The plan of a whole-state change is not repeated, and has what it
// read in its drift.
func readObjects(found discover.Result, final *tfjson.Plan, snapshot, private []byte) ([][2]string, error) {
	written := setOf(addresses(found.Writes))
	quiet := filter(found.Rebound, func(a string) bool { return !written[a] })
	inMemory := []byte("tfbraid: not stored")
	was, err := state.Digests(snapshot, inMemory, quiet)
	if err != nil {
		return nil, err
	}
	is, err := state.Digests(private, inMemory, quiet)
	if err != nil {
		return nil, err
	}
	drift := map[string]string{}
	if final != nil {
		for _, rc := range final.ResourceDrift {
			if rc.Change != nil {
				after, err := json.Marshal([]any{rc.DeposedKey, rc.Change.After})
				if err != nil {
					return nil, err
				}
				drift[rc.Address] += string(after) + "\n"
			}
		}
	}
	var out [][2]string
	for _, a := range quiet {
		if read := drift[a]; read != "" {
			out = append(out, [2]string{a, read})
		} else if is[a] != was[a] {
			out = append(out, [2]string{a, is[a]})
		}
	}
	return out, nil
}

// leavers returns the addresses of rebound at which the new provider found
// nothing and the plan writes nothing, as for an instance that the change also
// drops from for_each: the object leaves the state, and nothing destroys it.
func leavers(found discover.Result, final *tfjson.Plan, private []byte) ([]string, error) {
	there, err := state.Addresses(private)
	if err != nil {
		return nil, err
	}
	has, written := setOf(there), setOf(addresses(found.Writes))
	if final != nil {
		for _, rc := range final.ResourceDrift {
			if rc.Change != nil && rc.DeposedKey == "" && rc.Change.After == nil {
				if rc.PreviousAddress != "" {
					has[rc.PreviousAddress] = false
				}
				has[rc.Address] = false
			}
		}
	}
	for _, m := range found.Moves {
		has[m.To] = has[m.To] || has[m.From] // the state has it where it was
	}
	return filter(found.Rebound, func(a string) bool { return !has[a] && !written[a] }), nil
}

// leftBehind is the note for leavers.
func leftBehind(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "This change drops these resources and gives them another provider configuration as well, and that provider did not find them. " +
			"They leave the state when the plan is applied, and nothing destroys them: the old provider may still have the objects. " +
			"To destroy them, drop them in a change of its own, before the one of the provider.",
	}
}

// readElsewhere is the note for instances of rebound at which the new provider
// did not find what the state has. Nobody need have changed anything: the old
// provider may still have the object.
func readElsewhere(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "This change can give these resources another provider configuration, such as another alias, " +
			"and what was read through it is not what the state has. The plan is made from what was read. " +
			"Where it creates a resource, the new provider did not find the object: the old one may still have it, " +
			"nothing destroys it, and it is not in the state any more when the plan is applied. " + anotherObject,
	}
}
