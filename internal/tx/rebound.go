package tx

import (
	"cmp"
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
// alone, unless a repair is to apply the base to every instance of the
// resource (repair): it writes the name then, and its approval has to say so.
//
// The plans name the alias of a provider with for_each and not its instance.
// Where the state has one, discover.ProviderKeys says whether the change can
// alter which it is.
func rebound(in discover.Input, data []byte, tofu bool, repair []string) ([]rebinding, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	inBase := map[string]string{} // where the base has an object of the state
	if in.Base != nil {
		for to, from := range origins(in.Base) {
			inBase[from] = to
		}
	}
	var out, keyed []rebinding
	pending := map[string][]rebinding{} // by resource, what the base differs in as well
	loose := map[string]bool{}          // resources with an instance that is not repaired
	seen := map[string]bool{}
	for _, rc := range in.Head.ResourceChanges {
		was := cmp.Or(rc.PreviousAddress, rc.Address)
		from, inState := made[was]
		if rc.Mode != tfjson.ManagedResourceMode || !inState || seen[rc.Address] {
			continue
		}
		seen[rc.Address] = true
		to, _, has, err := providerOf(in.Head, rc.Address, from, tofu)
		if err != nil {
			return nil, err
		}
		if !has || builtIn(to.Source) && builtIn(from.Source) {
			continue // the configuration does not have it, or it cannot differ
		}
		before, had := state.Provider{}, false
		if in.Base != nil {
			if before, _, had, err = providerOf(in.Base, cmp.Or(inBase[was], was), from, tofu); err != nil {
				return nil, err
			}
		}
		r := rebinding{rc.Address, from.String(), to.String()}
		resource := resourceOf(rc.Address)
		loose[resource] = loose[resource] || !slices.Contains(repair, rc.Address)
		switch {
		case had && before != to:
			if from != to {
				out = append(out, r)
			}
		case from.Key != "":
			keyed = append(keyed, r)
		case sameProvider(from, to, in.Head, tofu):
		case !had:
			out = append(out, r)
		default:
			pending[resource] = append(pending[resource], r)
		}
	}
	for resource, list := range pending {
		if !loose[resource] {
			out = append(out, list...)
		}
	}
	differ, err := discover.ProviderKeys(in, reboundAddresses(keyed))
	if err != nil {
		return nil, err
	}
	for _, r := range keyed {
		if slices.Contains(differ, r.address) {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b rebinding) int { return strings.Compare(a.address, b.address) })
	return out, nil
}

// sameProvider reports whether nothing says that the state names another
// provider than the configuration. Where a module takes its provider from
// above and no block has settings, the plan does not say from where
// (providerSettings), and any module above counts.
func sameProvider(from, to state.Provider, plan *tfjson.Plan, tofu bool) bool {
	from.Source = sourceIn(plan, from.Source, tofu)
	return from == to || from.Source == to.Source && from.Alias == "" && to.Alias == "" &&
		(from.Module == "" || strings.HasPrefix(to.Module, from.Module+".module."))
}

// resourceOf returns the address of an instance without its key.
func resourceOf(address string) string {
	names, err := footprint.SplitAddress(address)
	if err != nil || len(names) == 0 || !strings.HasPrefix(names[len(names)-1], "[") {
		return address
	}
	return strings.TrimSuffix(address, names[len(names)-1])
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
			"nothing destroys it, and it is not in the state any more when the plan is applied.",
	}
}
