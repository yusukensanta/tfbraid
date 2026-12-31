package discover

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// maxFiles is the number of changed files up to which each gets its own key.
const maxFiles = 200

// Delta is what the head configuration plans beyond the base configuration,
// from the same state.
type Delta struct {
	// Targets are the addresses with a change that belongs to this change:
	// one that the base plan lacks or has with other values, one that both
	// plans show alike and whose result this change can alter all the same,
	// and those of Kept (DESIGN.md 13.1 step 2).
	Targets []string
	// Kept are the targets that the base plan changes in the same way and that
	// nothing ties to the configuration change: an earlier attempt of the
	// transaction wrote them, or they read what it wrote. The transaction
	// finishes them (13.7); they are not the doing of the change.
	Kept []string
	// Exclusive is not empty if the change cannot run beside any other. It
	// says why.
	Exclusive string
}

// Write is a change to one resource instance.
type Write struct {
	Address string
	Deposed string
	// Type is the resource type, and Provider the address of its provider as
	// the plan writes it.
	Type, Provider string
	Action         string // create, update, delete, replace, forget, or import
	// Origin is "diff" for a change that this configuration change causes, or
	// whose result it can alter, "pending" for one that the base configuration
	// plans alike, and "drift" for one that appeared when the real objects
	// were read.
	Origin string
	// Changed are the top-level attributes that an update changes.
	Changed []string
	Change  *tfjson.Change
	// Opaque reports that the apply of this write can do what no plan shows,
	// because the resource has a provisioner or triggers an action. Such a
	// write cannot be undone (DESIGN.md 13.4, 13.8).
	Opaque bool
	// Previous is the address under which the state has the object, if the
	// plan moves it to Address before it changes it (Result.Moves).
	Previous string
	// Again: the state has an object at the address, and the change gives the
	// resource another provider, or its provider other settings, which did not
	// find it. The write creates another, and the old one stays where it is.
	// Footprint sets it for another provider; for other settings whoever has
	// the checkouts does (Side).
	//
	// Other: they did find something, and it is not what the state has. An
	// object whose ID is its name can be there twice, in two regions, so what
	// the write updates, replaces, or destroys can be another object.
	Again, Other bool
}

// Move is an object that a plan has under another address than the state has
// it. The engine writes it to the state under the new address when the plan
// is applied, and under the old one the state then has nothing. It does so
// for a moved block, and by itself between a resource without count and the
// first instance of the same resource with count. OpenTofu from 1.11 on does
// it by itself for a module call that gets or loses count as well.
type Move struct{ From, To string }

// Implied reports whether the move is one that every engine makes by itself:
// between a resource without count and the first instance of the same
// resource. Such a move goes back when the configuration does. Any other
// needs a moved block, and a configuration from before that block has
// nothing that moves the object back: the engine would destroy it under the
// new address and create another under the old one.
//
// A move between a module call without count and its first instance, such as
// module.m.t.x and module.m[0].t.x, is not implied here, on purpose. OpenTofu
// 1.11.14, 1.12.13, and 1.13.11 make it by themselves, in both directions.
// Terraform 1.6.6, 1.15.9, 1.16.7, and 1.17.3 and OpenTofu 1.6.3 do not: they
// destroy and create, and move only with a block. What is asked here decides
// whether a rollback needs a loss accepted (DESIGN.md 13.8), and the record
// of a write does not know which engine will undo it. So the answer is the
// one that is safe with all of them, and with OpenTofu a rollback asks for a
// loss that it then does not cause.
func (m Move) Implied() bool { return m.To == m.From+"[0]" || m.From == m.To+"[0]" }

// moving says in the words of a footprint that a plan moves objects: the
// first of them, and how many more there are. moves are sorted.
func moving(moves []Move) string {
	switch more := len(moves) - 1; {
	case more < 0:
		return ""
	case more == 0:
		return fmt.Sprintf("%s moves to %s", moves[0].From, moves[0].To)
	case more == 1:
		return fmt.Sprintf("%s moves to %s, and 1 more object moves", moves[0].From, moves[0].To)
	default:
		return fmt.Sprintf("%s moves to %s, and %d more objects move", moves[0].From, moves[0].To, more)
	}
}

// movesOf returns the objects that a plan moves, sorted by the new address.
// A move is one of the address, whatever is planned for the object: also when
// nothing is, and once for an address that has a deposed object beside the
// current one.
func movesOf(plan *tfjson.Plan) []Move {
	var out []Move
	for _, rc := range managed(plan) {
		if move := (Move{rc.PreviousAddress, rc.Address}); move.From != "" && move.From != move.To && !slices.Contains(out, move) {
			out = append(out, move)
		}
	}
	slices.SortFunc(out, func(a, b Move) int { return cmp.Or(cmp.Compare(a.To, b.To), cmp.Compare(a.From, b.From)) })
	return out
}

// Result is the footprint of a change.
type Result struct {
	Writes []Write
	// Moves are the objects that the plan moves to another address, sorted by
	// the new address. A move changes no real object and is no write. An
	// object that is moved and changed is among Writes as well, under its new
	// address. The state changes at both addresses, so a commit takes both
	// (Touched, DESIGN.md 13.7).
	Moves []Move
	// Rebound are the instances that the change gives another provider
	// configuration (Input.Rebound). The state names it, so a commit takes them
	// as it takes what is written (Touched), and they are no writes.
	Rebound []string
	Claims  []footprint.Claim
	// Drift are the addresses in range whose real object differs from the
	// state.
	Drift []string
	// RepresentationOnly are those of Drift at which nobody changed the
	// object: the state has a null value where the provider reads an empty
	// collection, or the other way round (RepresentationOnly). A plan must be
	// made from what was read all the same, so they are in Drift.
	RepresentationOnly []string
	// Unforeseen are the addresses that the plan with refresh changes and the
	// head plan without refresh does not: something that the plans read has
	// changed since they were made.
	Unforeseen []string
	// Opaque are the addresses at which an apply of the change runs what no
	// plan shows: the writes of a resource with a provisioner or an action
	// trigger (Write.Opaque), and what the change makes of the result of an
	// external program. Sorted. Of a change that holds the whole state, only
	// the writes are listed.
	Opaque []string
	// Unfit are the places where the policy and the planned objects
	// disagree, by resource type and attribute. Each is a reason why the
	// change holds the whole state (13.5).
	Unfit []Unfit
	// WithoutRule are the resource types of the writes for which the policy
	// has no rule (13.4), sorted, each once. Of such an object tfbraid knows
	// the object itself and nothing that it touches. Empty for a change that
	// holds the whole state: that one runs beside no other.
	WithoutRule []string
}

// Unfit is an attribute that the rule of a resource type names and that the
// planned objects of the type do not have, or have as what cannot name an
// object. Every write of the type then goes without keys, in this plan and
// in the next one: the rule or the provider must change.
type Unfit struct {
	Type, Attribute string
	// Addresses are the writes of this plan that it was found for, sorted.
	Addresses []string
}

// Input is what Footprint works from.
type Input struct {
	// Base and Head are plans of the two configurations without refresh, from
	// one state. Base is nil if the base has no such root module.
	Base, Head *tfjson.Plan
	// Final is the head plan with refresh, limited to Delta.Targets unless the
	// change is exclusive. Nil if there was nothing to plan.
	Final                  *tfjson.Plan
	Delta                  Delta
	BaseConfig, HeadConfig Config
	// ChangedFiles are the files that differ between base and head, relative
	// to the repository.
	ChangedFiles []string
	// Earlier are the addresses that an earlier attempt of this transaction
	// recorded as its writes (DESIGN.md 13.3). Empty unless the plan is for the
	// retry of a transaction that was applied in part.
	Earlier []string
	// Drifted are the addresses whose real object an earlier round of planning
	// found to differ from the state, before the plans were made again from
	// what was read (DESIGN.md 13.1 step 5). The base plan then has the change
	// that brings such an object back, and it is a "drift" write all the same.
	// An address whose difference was one of representation only is among them
	// only if that round had a write there that came from reading the object.
	Drifted []string
	// Rebound are the instances of the state that the change gives another
	// provider configuration, such as another alias, under the addresses that
	// the head has them at (DESIGN.md 13.1, "Another provider"). No plan shows
	// that by itself.
	Rebound []string
	// Resettled reports that the change gives a provider other settings
	// (SettingsDiffer).
	Resettled bool
	// Policy says which real objects a type touches (DESIGN.md 13.4). It must
	// come from the base commit, never from the change. Nil has no rules: a
	// write then claims its own object only.
	Policy *verify.Policy
}

func action(rc *tfjson.ResourceChange) (string, error) {
	switch a := rc.Change.Actions; {
	case a.Replace(), len(a) == 2 && slices.Contains(a, tfjson.ActionCreate):
		return "replace", nil
	case a.Create():
		return "create", nil
	case a.Update():
		return "update", nil
	case a.Delete():
		return "delete", nil
	case a.Forget():
		return "forget", nil
	case a.NoOp() && rc.Change.Importing != nil:
		return "import", nil
	case a.NoOp(), a.Read():
		return "", nil
	default:
		return "", errtext.Errorf("%s: unsupported actions %v", errtext.Name(rc.Address), a)
	}
}

func managed(plan *tfjson.Plan) []*tfjson.ResourceChange {
	if plan == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(plan.ResourceChanges), func(rc *tfjson.ResourceChange) bool {
		return rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil
	})
}

func id(rc *tfjson.ResourceChange) string { return rc.Address + "\x00" + rc.DeposedKey }

// changes returns the changes of a plan that are not no-ops.
func changes(plan *tfjson.Plan) (map[string]*tfjson.ResourceChange, error) {
	out := map[string]*tfjson.ResourceChange{}
	for _, rc := range managed(plan) {
		a, err := action(rc)
		if err != nil {
			return nil, err
		}
		if a != "" {
			out[id(rc)] = rc
		}
	}
	return out, nil
}

// Diff compares the two plans and configurations of in. It does not use
// in.Final and in.Delta.
func Diff(in Input) (Delta, error) {
	d := Delta{Exclusive: exclusive(in)}
	before, err := changes(in.Base)
	if err != nil {
		return d, err
	}
	after, err := changes(in.Head)
	if err != nil {
		return d, err
	}
	alike := map[string]bool{} // address -> the plans leave a value of it open
	for key, rc := range after {
		if b, ok := before[key]; ok && sameChange(b.Change, rc.Change) {
			// Planned without this change, too, as far as the plans show.
			alike[rc.Address] = alike[rc.Address] || hasUnknown(rc.Change.AfterUnknown)
			continue
		}
		if !slices.Contains(d.Targets, rc.Address) {
			d.Targets = append(d.Targets, rc.Address)
		}
	}
	maps.DeleteFunc(alike, func(address string, _ bool) bool { return slices.Contains(d.Targets, address) })
	own, kept, err := belonging(in, after, alike)
	if err != nil {
		return d, err
	}
	d.Targets, d.Kept = append(append(d.Targets, own...), kept...), kept
	slices.Sort(d.Targets)
	return d, nil
}

// belonging picks, from the addresses that the plans of base and head change
// alike, those that belong to this change all the same. Leaving one of them
// out would end the transaction without a change that only it can make, and
// the report would say that the change is in (DESIGN.md 13.1 step 2).
//
// own: the plans are alike only because a value is not known yet, and the
// configuration change can alter what that value will be. It can when the
// block of the resource differs, or when the resource reads, through locals,
// variables, module calls, data sources, and other resources, a definition
// or file that differs. A change whose planned values are all known is never
// one of these: applying it gives the same result with and without this
// change.
//
// kept: an earlier attempt of this transaction recorded the address as its
// write, or the address reads such a one that the head plan still changes. A
// creation that failed leaves an object that every plan replaces, the base
// plan too, and with it everything that reads the object changes in both.
//
// Both rules can take in a change that waits on the base branch for a reason
// of its own. That is the safe side: it is applied with the values of this
// configuration, and the plan shows it.
func belonging(in Input, after map[string]*tfjson.ResourceChange, alike map[string]bool) (own, kept []string, err error) {
	if len(alike) == 0 {
		return nil, nil, nil
	}
	w, instances, err := headWalker(in)
	if err != nil {
		return nil, nil, err
	}
	differing, err := footprint.New(definitions(in, instances))
	if err != nil {
		return nil, nil, err
	}
	var again []footprint.Claim
	for _, rc := range after {
		if slices.Contains(in.Earlier, rc.Address) {
			again = append(again, footprint.Claim{Key: footprint.Addr(rc.Address), Mode: footprint.Write})
		}
	}
	retried, err := footprint.New(again)
	if err != nil {
		return nil, nil, err
	}
	for _, address := range slices.Sorted(maps.Keys(alike)) {
		// The address itself is read, too: its own block may differ, and it
		// may be one that the earlier attempt recorded.
		reads := []footprint.Claim{{Key: footprint.Addr(address), Mode: footprint.Read}}
		for _, key := range w.upstream(address) {
			reads = append(reads, footprint.Claim{Key: key, Mode: footprint.Read})
		}
		reading, err := footprint.New(reads)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case alike[address] && len(footprint.Conflicts(reading, differing)) > 0:
			own = append(own, address)
		case len(footprint.Conflicts(reading, retried)) > 0:
			kept = append(kept, address)
		}
	}
	return own, kept, nil
}

// hasUnknown reports whether a planned value has a part that is not known
// before the apply. v is the after_unknown of a change: true stands for such
// a part.
func hasUnknown(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case map[string]any:
		for _, x := range v {
			if hasUnknown(x) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, hasUnknown)
	}
	return false
}

// exclusive says why a change cannot run beside any other, or returns "". These
// are the changes whose effect on other resources is not analysed.
func exclusive(in Input) string {
	if why := moving(movesOf(in.Head)); why != "" {
		// While a move is pending, plans limited by -target fail.
		return why
	}
	for _, mod := range slices.Sorted(maps.Keys(union(in.BaseConfig, in.HeadConfig))) {
		base, head := cmp.Or(in.BaseConfig[mod], &Module{}), cmp.Or(in.HeadConfig[mod], &Module{})
		if base.JSON || head.JSON {
			return "configuration in JSON syntax is not analysed"
		}
		for _, typ := range slices.Sorted(maps.Keys(union(base.Other, head.Other))) {
			// The plan shows what import and removed blocks do. Check blocks
			// change nothing.
			if base.Other[typ] != head.Other[typ] && !slices.Contains([]string{"import", "removed", "check"}, typ) {
				return typ + " block changed"
			}
		}
	}
	if in.Resettled {
		// The block of the provider is the same, and what it reads is not: any
		// resource can be somewhere else, as with another block.
		return "what a provider block reads changed"
	}
	if root := in.HeadConfig[""]; root != nil && slices.Contains(in.ChangedFiles, path.Join(root.Dir, ".terraform.lock.hcl")) {
		return "provider lock file changed"
	}
	return ""
}

func sameChange(a, b *tfjson.Change) bool {
	return reflect.DeepEqual(a.Actions, b.Actions) && reflect.DeepEqual(a.After, b.After) &&
		reflect.DeepEqual(a.AfterUnknown, b.AfterUnknown) && reflect.DeepEqual(a.ReplacePaths, b.ReplacePaths) &&
		reflect.DeepEqual(a.Importing, b.Importing)
}

// changedAttributes returns the top-level attributes that differ or are not
// known before the apply.
func changedAttributes(c *tfjson.Change) []string {
	before, _ := c.Before.(map[string]any)
	after, _ := c.After.(map[string]any)
	unknown, _ := c.AfterUnknown.(map[string]any)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(unknown)) {
		if !reflect.DeepEqual(unknown[name], false) {
			out = append(out, name)
		}
	}
	for name := range before {
		if v, ok := after[name]; !ok || !reflect.DeepEqual(v, before[name]) {
			out = append(out, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Touched returns the addresses at which the apply of the plan changes the
// state: those of its writes, for every move the address that the object
// leaves and the one that it comes to, and the instances that get another
// provider configuration. That is what a commit takes from the
// state of the engine (DESIGN.md 13.7): with the new address alone, the shared
// state would keep the object under the old one as well. Each address is
// there once, the writes first.
func (r Result) Touched() []string {
	var out []string
	add := func(address string) {
		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	for _, w := range r.Writes {
		add(w.Address)
	}
	for _, m := range r.Moves {
		add(m.From)
		add(m.To)
	}
	for _, address := range r.Rebound {
		add(address)
	}
	return out
}

// Footprint computes what a change writes and reads.
func Footprint(in Input) (Result, error) {
	var res Result
	pending, err := changes(in.Base)
	if err != nil {
		return res, err
	}
	foreseen, err := changes(in.Head)
	if err != nil {
		return res, err
	}
	claims := claimSet{}
	var opaque []string // why the change has effects that no plan shows
	if in.Final != nil {
		for _, rc := range managed(in.Final) {
			previous := ""
			if rc.PreviousAddress != rc.Address {
				previous = rc.PreviousAddress
			}
			a, err := action(rc)
			if err != nil {
				return res, err
			}
			if a == "" {
				continue
			}
			w := Write{
				Address: rc.Address, Deposed: rc.DeposedKey, Type: rc.Type, Provider: rc.ProviderName,
				Action: a, Origin: "drift", Change: rc.Change, Previous: previous,
			}
			if slices.Contains(in.Delta.Targets, rc.Address) && !slices.Contains(in.Delta.Kept, rc.Address) {
				w.Origin = "diff"
			} else if _, ok := pending[id(rc)]; ok && !slices.Contains(in.Drifted, rc.Address) {
				w.Origin = "pending"
			}
			if _, ok := foreseen[id(rc)]; !ok {
				res.Unforeseen = append(res.Unforeseen, rc.Address)
			}
			w.Again = a == "create" && slices.Contains(in.Rebound, rc.Address)
			if a == "update" {
				w.Changed = changedAttributes(rc.Change)
			}
			why, err := opaqueWrite(in, w)
			if err != nil {
				return res, err
			}
			if w.Opaque = why != ""; w.Opaque {
				opaque = append(opaque, why)
				res.Opaque = append(res.Opaque, w.Address)
			}
			res.Writes = append(res.Writes, w)
			claims.write(footprint.Addr(rc.Address), w.Changed, w.Origin+": "+a)
		}
		for _, rc := range in.Final.ResourceDrift {
			res.Drift = append(res.Drift, rc.Address)
		}
		slices.Sort(res.Drift)
		res.Drift = slices.Compact(res.Drift)
		res.RepresentationOnly = RepresentationOnlyAddresses(in.Final.ResourceDrift)
		slices.Sort(res.Unforeseen)
		res.Unforeseen = slices.Compact(res.Unforeseen)
	}
	slices.SortFunc(res.Writes, func(a, b Write) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.Deposed, b.Deposed))
	})
	slices.Sort(res.Opaque)
	res.Opaque = slices.Compact(res.Opaque)
	res.Moves = movesOf(in.Final)
	// Before the definitions, whose claims on the same addresses say less.
	for _, address := range in.Rebound {
		// Of a write, too: the commit takes the whole object, not only what
		// the write changes.
		claims.write(footprint.Addr(address), nil, footprint.Rebound)
		if module := reboundIn(in, address); module != "" {
			if _, claimed := claims[claimID{footprint.Addr(module), footprint.Write}]; !claimed {
				claims.write(footprint.Addr(module), nil, providersChanged)
			}
		}
		res.Rebound = append(res.Rebound, address)
	}

	w, instances, err := headWalker(in)
	if err != nil {
		return res, err
	}
	for _, c := range definitions(in, instances) {
		// A resource whose block differs is claimed even if the plan changes
		// nothing there: other transactions have planned with the old
		// definition. A planned change has its claim already.
		if _, planned := claims[claimID{c.Key, footprint.Write}]; !planned || !strings.HasPrefix(string(c.Key), "addr:") {
			claims.write(c.Key, nil, c.Reason)
		}
	}

	// The real objects that the writes touch (13.5, layer 1). A change that
	// holds the whole state needs no such claims.
	whole := in.Delta.Exclusive
	if whole == "" && len(res.Moves) > 0 {
		// The plans without refresh show every move, so Diff has said so
		// already. Should a plan that is applied move what they did not, it
		// is no less a change of the whole state.
		whole = moving(res.Moves)
	}
	if whole == "" {
		whole, res.Unfit = realKeys(in, &w, res.Writes, claims)
	}
	if whole == "" {
		for _, write := range res.Writes {
			if kind, without := in.Policy.WithoutRule(write.Type); without {
				res.WithoutRule = append(res.WithoutRule, kind)
			}
		}
		slices.Sort(res.WithoutRule)
		res.WithoutRule = slices.Compact(res.WithoutRule)
	}
	if whole != "" {
		// The whole state covers every conflict. The addresses are kept beside
		// it: the record of a transaction must say what it wrote, for the
		// outputs at landing and for recovery.
		res.Claims = []footprint.Claim{{Key: footprint.All, Mode: footprint.Write, Reason: whole}}
		for _, w := range res.Writes {
			c := claims[claimID{footprint.Addr(w.Address), footprint.Write}]
			if !slices.ContainsFunc(res.Claims, func(x footprint.Claim) bool { return x.Key == c.Key }) {
				res.Claims = append(res.Claims, c)
			}
		}
		for _, address := range res.Rebound {
			c := claims[claimID{footprint.Addr(address), footprint.Write}]
			if !slices.ContainsFunc(res.Claims, func(x footprint.Claim) bool { return x.Key == c.Key }) {
				res.Claims = append(res.Claims, c)
			}
		}
		return res, nil
	}

	// What the plan depended on: everything that the written resources read,
	// and everything read by resources that read what is written (13.1).
	written, err := footprint.New(claims.sorted())
	if err != nil {
		return res, err
	}
	for _, key := range slices.Sorted(maps.Keys(instances)) {
		addresses := slices.Sorted(slices.Values(instances[key]))
		path, name, _ := strings.Cut(key, "\x00")
		module := in.HeadConfig[path]
		if module == nil || module.Symbols[name] == nil {
			continue // deleted, so it reads nothing
		}
		for _, address := range addresses {
			inst, _, _ := splitAddress(address)
			w.reads, w.seen, w.external = map[footprint.Key]bool{}, map[string]bool{}, ""
			w.follow(inst, name, module.Symbols[name])
			var reads []footprint.Claim
			for _, k := range slices.Sorted(maps.Keys(w.reads)) {
				reads = append(reads, footprint.Claim{Key: k, Mode: footprint.Read, Reason: "read by " + address})
			}
			if _, writes := claims[claimID{footprint.Addr(address), footprint.Write}]; !writes {
				reading, err := footprint.New(reads)
				if err != nil {
					return res, err
				}
				if len(footprint.Conflicts(reading, written)) == 0 {
					continue
				}
			}
			for _, c := range reads {
				if _, ok := claims[claimID{c.Key, c.Mode}]; !ok {
					claims[claimID{c.Key, c.Mode}] = c
				}
			}
			if w.external != "" {
				opaque = append(opaque, address+" reads "+w.external+", which runs a program")
				res.Opaque = append(res.Opaque, address)
			}
		}
	}
	// One domain for everything that no plan shows (13.4). A change that is
	// exclusive needs no such claim: it has returned above.
	if len(opaque) > 0 {
		slices.Sort(opaque)
		opaque = slices.Compact(opaque)
		reason := opaque[0]
		if more := len(opaque) - 1; more > 0 {
			reason += fmt.Sprintf(", and %d more", more)
		}
		claims.write(footprint.Opaque, nil, reason)
		slices.Sort(res.Opaque)
		res.Opaque = slices.Compact(res.Opaque)
	}
	// A change of .gitattributes above a changed file changes what a checkout
	// has there, and neither change names the files of the other. A change that
	// claims nothing has nothing that another one could spoil.
	if len(claims) > 0 {
		for _, c := range attributes(in.ChangedFiles) {
			claims[claimID{c.Key, c.Mode}] = c
		}
	}
	res.Claims = claims.sorted()
	return res, nil
}

// headWalker returns a walker of the head configuration, and the addresses
// that the head plan has for each resource block: static module path, NUL,
// and the resource.
func headWalker(in Input) (walker, map[string][]string, error) {
	instances := map[string][]string{}
	w := walker{cfg: in.HeadConfig, known: map[string]bool{}}
	for _, rc := range managed(in.Head) {
		inst, rest, err := splitAddress(rc.Address)
		if err != nil {
			return w, nil, err
		}
		for i := range inst {
			w.known[strings.Join(inst[:i+1], ".")] = true
		}
		key := static(inst) + "\x00" + strings.Join(rest[:min(2, len(rest))], ".")
		instances[key] = append(instances[key], rc.Address)
	}
	return w, instances, nil
}

const providersChanged = "the choice of a provider changed"

// definitions returns a write claim for everything that is defined
// differently in the two configurations: locals, variables and their values,
// outputs, data sources, module calls and their arguments, the instances of
// resource blocks, and files. Two claims can have one key.
func definitions(in Input, instances map[string][]string) []footprint.Claim {
	var out []footprint.Claim
	add := func(key footprint.Key, reason string) {
		out = append(out, footprint.Claim{Key: key, Mode: footprint.Write, Reason: reason})
	}
	for _, path := range slices.Sorted(maps.Keys(union(in.BaseConfig, in.HeadConfig))) {
		base, head := cmp.Or(in.BaseConfig[path], &Module{}), cmp.Or(in.HeadConfig[path], &Module{})
		for _, key := range slices.Sorted(maps.Keys(union(base.Symbols, head.Symbols))) {
			b, h := base.Symbols[key], head.Symbols[key]
			differs := b == nil || h == nil || b.Digest != h.Digest
			kind, name, _ := strings.Cut(key, ".")
			switch kind {
			case "local", "var", "output", "data":
				if differs {
					add(footprint.Symbol(path, key), "definition changed")
				}
			case "module":
				child := strings.TrimPrefix(path+".module."+name, ".")
				if differs {
					add(footprint.Symbol(path, key), "module call changed")
					if b != nil && h != nil && b.Providers != h.Providers {
						// Whatever is in the module, or comes into it, gets
						// its provider from here, and its own block does
						// not say so.
						prefixes, whole := holders(instances, path)
						for _, at := range prefixes {
							if !whole {
								at = strings.TrimPrefix(at+".module."+name, ".")
							}
							add(footprint.Addr(at), providersChanged)
						}
					}
					continue
				}
				for _, arg := range slices.Sorted(maps.Keys(union(b.Args, h.Args))) {
					if x, y := b.Args[arg], h.Args[arg]; x == nil || y == nil || x.Digest != y.Digest {
						add(footprint.Symbol(child, "var."+arg), "module argument changed")
					}
				}
			default: // a resource block
				if differs {
					for _, address := range instances[path+"\x00"+key] {
						add(footprint.Addr(address), "definition changed")
					}
					if b != nil && h != nil && b.Providers != h.Providers {
						// An instance that another change brings would be made
						// with the provider of before. Where the resource has
						// instances, both changes read what for_each reads.
						prefixes, whole := holders(instances, path)
						for _, at := range prefixes {
							if whole {
								add(footprint.Addr(at), providersChanged)
							} else if len(instances[path+"\x00"+key]) == 0 {
								add(footprint.Addr(strings.TrimPrefix(at+"."+key, ".")), providersChanged)
							}
						}
					}
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(union(variables(in.Base), variables(in.Head)))) {
		if !reflect.DeepEqual(variables(in.Base)[name], variables(in.Head)[name]) {
			add(footprint.Symbol("", "var."+name), "value changed")
		}
	}
	var files []string
	for _, file := range in.ChangedFiles {
		if !isConfig(file) {
			files = append(files, file)
		}
	}
	if len(files) > maxFiles {
		add(footprint.File(""), fmt.Sprintf("%d files changed", len(files)))
		return out
	}
	for _, file := range files {
		add(footprint.File(file), "file changed")
	}
	return out
}

// holders returns the addresses to claim for all that is in the module at a
// static path or comes into it: each instance of the module that the head plan
// has resources in, or below. Where a module above has instances with a key,
// another change can bring one more, with all that is in it, and no address of
// this plan names that one: the outermost such module is claimed then, and
// whole says that this is more than the module that was asked for. The same
// goes for the outermost module of all if the plan has nothing there.
func holders(instances map[string][]string, path string) (prefixes []string, whole bool) {
	if path == "" {
		return []string{""}, false
	}
	found := map[string]bool{}
	for key, addresses := range instances {
		at, _, _ := strings.Cut(key, "\x00")
		if at != path && !strings.HasPrefix(at, path+".module.") {
			continue
		}
		for _, address := range addresses {
			inst, _, err := splitAddress(address)
			if err != nil {
				continue
			}
			inst = inst[:strings.Count("."+path, ".module.")]
			if outer := outermostKeyed(inst); outer != "" {
				return []string{outer}, true
			}
			found[strings.Join(inst, ".")] = true
		}
	}
	if len(found) == 0 {
		outer, _, _ := strings.Cut(strings.TrimPrefix(path, "module."), ".module.")
		return []string{"module." + outer}, true // it can get a key as well
	}
	return slices.Sorted(maps.Keys(found)), false
}

// outermostKeyed returns the address, without its key, of the first of the
// modules that has one, or "".
func outermostKeyed(inst []string) string {
	for i, step := range inst {
		if name, _, keyed := strings.Cut(step, "["); keyed {
			return strings.Join(append(slices.Clone(inst[:i]), name), ".")
		}
	}
	return ""
}

// reboundIn returns the module to claim for an instance that gets another
// provider, or "" for none. It is that of holders where a module above has
// keys. Otherwise it is the module itself if the block of the resource chooses
// the same provider as before: then the module got another one, and whatever
// comes into it gets that, too.
func reboundIn(in Input, address string) string {
	inst, rest, err := splitAddress(address)
	if err != nil || len(inst) == 0 || len(rest) < 2 {
		return ""
	}
	if outer := outermostKeyed(inst); outer != "" {
		return outer
	}
	base, head := in.BaseConfig[static(inst)], in.HeadConfig[static(inst)]
	if base == nil || head == nil {
		return ""
	}
	b, h := base.Symbols[rest[0]+"."+rest[1]], head.Symbols[rest[0]+"."+rest[1]]
	if b == nil || h == nil || b.Providers != h.Providers {
		return ""
	}
	return strings.Join(inst, ".")
}

// ProviderKeys returns those of the addresses whose instance of a provider
// with for_each (OpenTofu) the change can alter. A plan names the alias and
// not the instance: that one is an expression at the resource or at a module
// call, and it differs if something that it reads does. each.key and each.value
// stand in it for what for_each reads. More can be returned than differ, which
// has them read once more and does no harm.
func ProviderKeys(in Input, addresses []string) ([]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	w, instances, err := headWalker(in)
	if err != nil {
		return nil, err
	}
	differing, err := footprint.New(definitions(in, instances))
	if err != nil {
		return nil, err
	}
	w.through = true
	var out []string
	for _, address := range addresses {
		inst, rest, err := splitAddress(address)
		if err != nil {
			return nil, err
		}
		w.reads, w.seen = map[footprint.Key]bool{}, map[string]bool{}
		if module := w.cfg[static(inst)]; module != nil && len(rest) > 1 {
			if sym := module.Symbols[rest[0]+"."+rest[1]]; sym != nil {
				for _, attribute := range []string{"provider", "for_each", "count"} {
					for _, r := range sym.Attrs[attribute] {
						w.ref(inst, r)
					}
				}
			}
		}
		reads := []footprint.Claim{{Key: footprint.Addr(address), Mode: footprint.Read}}
		for i := range inst {
			parent := inst[:i]
			call, _, _ := strings.Cut(inst[i], "[")
			if module := w.cfg[static(parent)]; module != nil && module.Symbols[call] != nil {
				// The call as a whole: of the symbols in the module the walk
				// says which count.
				if before := in.BaseConfig[static(parent)]; before == nil || before.Symbols[call] == nil || before.Symbols[call].Digest != module.Symbols[call].Digest {
					out = append(out, address)
				}
				w.follow(parent, call, module.Symbols[call])
			}
		}
		for key := range w.reads {
			reads = append(reads, footprint.Claim{Key: key, Mode: footprint.Read})
		}
		reading, err := footprint.New(reads)
		if err != nil {
			return nil, err
		}
		if len(footprint.Conflicts(reading, differing)) > 0 {
			out = append(out, address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// attributes returns the claims of a change on .gitattributes files: it writes
// those that are among its files, and it reads the one in each directory above
// each file, there or not. If that is very many, it reads all.
func attributes(files []string) []footprint.Claim {
	above := map[string]bool{}
	var out []footprint.Claim
	for _, file := range files {
		dir := strings.TrimSuffix(strings.TrimSuffix(file, path.Base(file)), "/")
		if path.Base(file) == ".gitattributes" {
			out = append(out, footprint.Claim{Key: footprint.Attributes(dir), Mode: footprint.Write, Reason: "attributes changed"})
		}
		for above[dir] = true; dir != ""; above[dir] = true {
			dir = strings.TrimPrefix(path.Dir("/"+dir), "/")
		}
	}
	const reason = "attributes of a changed file"
	if len(above) > maxFiles {
		return append(out, footprint.Claim{Key: footprint.AllAttributes, Mode: footprint.Read, Reason: reason})
	}
	for _, dir := range slices.Sorted(maps.Keys(above)) {
		out = append(out, footprint.Claim{Key: footprint.Attributes(dir), Mode: footprint.Read, Reason: reason})
	}
	return out
}

// Stale returns the addresses which show that the plans without refresh were
// made from values that are out of date (DESIGN.md 13.1 step 5): those whose
// real object differs from the state and which the footprint names, for reading
// or for writing, and those with a change that only the plan with refresh has.
// What these plans gave may then be incomplete, because another resource can
// change with the new values. A difference of representation only counts like
// any other here: a configuration can tell null from an empty collection.
//
// An object that differs but that the footprint does not name was not read to
// make the plan. It is not returned: reconciliation deals with it (13.9).
func Stale(res Result) ([]string, error) {
	named, err := footprint.New(slices.DeleteFunc(slices.Clone(res.Claims), func(c footprint.Claim) bool {
		return c.Key != footprint.All && !strings.HasPrefix(string(c.Key), "addr:")
	}))
	if err != nil {
		return nil, err
	}
	out := slices.Clone(res.Unforeseen)
	for _, address := range res.Drift {
		// A write of the whole object overlaps every claim on the address, on
		// one of its attributes, or on a resource or module that contains it.
		object, err := footprint.New([]footprint.Claim{{Key: footprint.Addr(address), Mode: footprint.Write}})
		if err != nil {
			return nil, err
		}
		if len(footprint.Conflicts(object, named)) > 0 {
			out = append(out, address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// realKeys adds the claims on the real objects that the writes touch. If the
// plan does not tell them for a write, it returns why, and the change must
// hold the whole state: a missing key would be a conflict that nobody finds.
// Where the reason is that a rule does not fit the objects of its type, it
// also returns the rule's type and attribute, once for all such writes.
func realKeys(in Input, w *walker, writes []Write, claims claimSet) (string, []Unfit) {
	var whole []string
	unfit := map[[2]string][]string{} // type and attribute -> addresses
	for _, write := range writes {
		change := verify.Change{
			Address: write.Address, Type: write.Type, Provider: write.Provider,
			Before: write.Change.Before, After: write.Change.After, Replaced: write.Action == "replace", AfterUnknown: write.Change.AfterUnknown,
			BeforeSensitive: write.Change.BeforeSensitive, AfterSensitive: write.Change.AfterSensitive,
			OwnCreate: func(attribute string) bool { return w.ownCreate(in.Final, write.Address, attribute) },
			Generated: func(attribute string) bool { return w.unset(write.Address, attribute) },
			Filled:    func(attribute string) bool { return filled(in.HeadConfig, in.Final, write, attribute) },
		}
		found, why := in.Policy.Keys(change)
		if why != "" {
			whole = append(whole, why)
			for _, attribute := range in.Policy.Unfit(change) {
				at := [2]string{write.Type, attribute}
				if !slices.Contains(unfit[at], write.Address) {
					unfit[at] = append(unfit[at], write.Address)
				}
			}
			continue
		}
		for _, c := range found {
			claims.add(c)
		}
		for _, c := range in.Policy.TypeKey(change) {
			claims.add(c) // once for the type, whatever the number of its writes
		}
	}
	if len(whole) == 0 {
		return "", nil
	}
	var rules []Unfit
	for at, addresses := range unfit {
		slices.Sort(addresses)
		rules = append(rules, Unfit{Type: at[0], Attribute: at[1], Addresses: addresses})
	}
	slices.SortFunc(rules, func(a, b Unfit) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.Attribute, b.Attribute))
	})
	slices.Sort(whole)
	whole = slices.Compact(whole)
	if more := len(whole) - 1; more > 0 {
		return fmt.Sprintf("%s, and %d more", whole[0], more), rules
	}
	return whole[0], rules
}

// unset reports whether the configuration of the resource at address leaves
// the argument that an attribute path starts with unset. It is false when the
// resource is not found in the configuration: then nothing can be told.
func (w *walker) unset(address, attribute string) bool {
	inst, rest, err := splitAddress(address)
	if err != nil || len(rest) < 2 {
		return false
	}
	module := w.cfg[static(inst)]
	if module == nil || module.Symbols[rest[0]+"."+rest[1]] == nil {
		return false
	}
	top, _, _ := strings.Cut(attribute, ".")
	_, set := module.Symbols[rest[0]+"."+rest[1]].Attrs[top]
	return !set
}

// ownCreate reports whether a value of the instance at address, which the
// plan does not know, comes only from resources that the plan creates or
// replaces. Then it names an object that nobody else can refer to yet (13.5).
// attribute is a path as the policy writes it; where the value comes from is
// asked of the whole argument or block that the path starts with, which can
// only find more sources.
//
// The answer is yes only if the expression reads at least one resource that
// the plan creates or replaces, and nothing that could make the value unknown
// otherwise: no resource that the plan updates or deletes, none that the plan
// does not show, no data source, and no each.value. A resource that the plan
// leaves alone is fine, since all of its values are known. An argument that
// the configuration does not set is filled in by the provider, with an object
// of its choice: that gives no.
//
// A replacement makes a new object like a create, and it also ends an object
// that others may refer to. It counts only if its own write claims that old
// object, by an ID that the plan knows: then whoever touches the old object
// conflicts with this change, whatever the new one is called. Without such
// an ID the answer is no.
func (w *walker) ownCreate(final *tfjson.Plan, address, attribute string) bool {
	inst, rest, err := splitAddress(address)
	if err != nil || len(rest) < 2 {
		return false
	}
	module := w.cfg[static(inst)]
	if module == nil || module.Symbols[rest[0]+"."+rest[1]] == nil {
		return false
	}
	top, _, _ := strings.Cut(attribute, ".")
	refs, set := module.Symbols[rest[0]+"."+rest[1]].Attrs[top]
	if !set {
		return false
	}
	w.reads, w.seen, w.external, w.data, w.each = map[footprint.Key]bool{}, map[string]bool{}, "", false, false
	for _, r := range refs {
		w.ref(inst, r)
	}
	if w.data || w.each {
		return false
	}
	created := false
	for key := range w.reads {
		read, isAddress := strings.CutPrefix(string(key), "addr:")
		if !isAddress {
			continue
		}
		read, _, _ = strings.Cut(read, "#")
		planned := false
		for _, rc := range managed(final) {
			// The address of an instance, or of a resource with all its instances.
			if rc.Address != read && !strings.HasPrefix(rc.Address, read+"[") {
				continue
			}
			planned = true
			switch a, err := action(rc); {
			case err != nil:
				return false
			case a == "create":
				created = true
			case a == "replace" && verify.Identified(rc.Change.Before, rc.Change.BeforeSensitive):
				created = true
			case a != "":
				return false
			}
		}
		if !planned {
			return false
		}
	}
	return created
}

// opaqueWrite says why applying w can do what no plan shows, or returns "".
// Which provisioners run depends on the action, on when and on_failure, and on
// the engine. tfbraid does not guess: a provisioner counts for every action,
// and whether the base or the head configuration has it.
func opaqueWrite(in Input, w Write) (string, error) {
	inst, rest, err := splitAddress(w.Address)
	if err != nil {
		return "", err
	}
	block := strings.Join(rest[:min(2, len(rest))], ".")
	for _, cfg := range []Config{in.HeadConfig, in.BaseConfig} {
		if m := cfg[static(inst)]; m != nil && m.Symbols[block] != nil && m.Symbols[block].Opaque != "" {
			return w.Address + " has " + m.Symbols[block].Opaque, nil
		}
	}
	if w.Action == "delete" {
		// The removed block is not matched with the address: it may be in
		// another module than the resource, and it is rare.
		for _, path := range slices.Sorted(maps.Keys(in.HeadConfig)) {
			if in.HeadConfig[path].RemovedProvisioner {
				return w.Address + " is deleted, and a removed block has a provisioner", nil
			}
		}
	}
	return "", nil
}

func variables(plan *tfjson.Plan) map[string]*tfjson.PlanVariable {
	if plan == nil {
		return nil
	}
	return plan.Variables
}

func isConfig(file string) bool {
	file = strings.TrimSuffix(file, ".json")
	return strings.HasSuffix(file, ".tf") || strings.HasSuffix(file, ".tofu")
}

func union[V any](a, b map[string]V) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

type claimID struct {
	key  footprint.Key
	mode footprint.Mode
}

type claimSet map[claimID]footprint.Claim

// write adds a write. Two writes of one key combine to a write of unknown
// extent.
func (s claimSet) write(key footprint.Key, changed []string, reason string) {
	id := claimID{key, footprint.Write}
	old, ok := s[id]
	if ok {
		changed, reason = nil, old.Reason+"; "+reason
	}
	s[id] = footprint.Claim{Key: key, Mode: footprint.Write, Changed: changed, Reason: reason, Addresses: old.Addresses}
}

// add adds a claim in any mode. A second read or shared change of one key
// says nothing new but the address of the write that makes it, which the
// claim keeps beside those that it has.
func (s claimSet) add(c footprint.Claim) {
	id := claimID{c.Key, c.Mode}
	old, ok := s[id]
	if c.Mode == footprint.Write {
		s.write(c.Key, c.Changed, c.Reason)
	} else if !ok {
		s[id] = c
	}
	merged := s[id]
	merged.Addresses = slices.Clone(old.Addresses)
	for _, address := range c.Addresses {
		if !slices.Contains(merged.Addresses, address) {
			merged.Addresses = append(merged.Addresses, address)
		}
	}
	slices.Sort(merged.Addresses)
	s[id] = merged
}

func (s claimSet) sorted() []footprint.Claim {
	return slices.SortedFunc(maps.Values(s), func(a, b footprint.Claim) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.Mode, b.Mode))
	})
}

// splitAddress splits an instance address into its module instances, such as
// `module.a["k"]`, and the rest.
func splitAddress(address string) (inst, rest []string, err error) {
	tokens, err := footprint.SplitAddress(address)
	if err != nil {
		return nil, nil, err
	}
	i := 0
	for i+1 < len(tokens) && tokens[i] == "module" {
		step := "module." + tokens[i+1]
		i += 2
		if i < len(tokens) && strings.HasPrefix(tokens[i], "[") {
			step += tokens[i]
			i++
		}
		inst = append(inst, step)
	}
	return inst, tokens[i:], nil
}

// ResourceOf returns the address of the resource that an instance belongs to,
// without the keys of its modules, as Place.Reads has them. An address that
// cannot be read is returned as it is.
func ResourceOf(address string) string {
	inst, rest, err := splitAddress(address)
	if err != nil || len(rest) < 2 {
		return address
	}
	return strings.TrimPrefix(static(inst)+"."+rest[0]+"."+rest[1], ".")
}

// static returns the module path of module instances, without their keys.
func static(inst []string) string {
	steps := make([]string, len(inst))
	for i, step := range inst {
		steps[i], _, _ = strings.Cut(step, "[")
	}
	return strings.Join(steps, ".")
}

// walker collects what a definition reads, through locals, variables, module
// outputs, and data sources, up to the resources that the values come from.
type walker struct {
	cfg   Config
	known map[string]bool // module instances that have resources

	reads map[footprint.Key]bool
	seen  map[string]bool
	// external is a data source of the type external that the walk has come
	// through, or "". Reading it runs a program (13.4).
	external string
	// data and each report that the walk has come through a data source, and
	// that it has met each.value, whose source the reference does not name.
	data, each bool
	// through makes the walk go on at a resource, into what its block reads,
	// and from an argument of a module call into what the call itself reads.
	// Without it the walk ends there: a plan reads the values of a resource,
	// and how they came about is the business of that resource's own plan.
	through bool
}

// upstream returns everything that the values of the resource instance at
// address can come from: what its block reads, and what the resources that
// it reads read in turn. A resource that the configuration lacks reads
// nothing.
func (w *walker) upstream(address string) []footprint.Key {
	inst, rest, err := splitAddress(address)
	if err != nil || len(rest) < 2 {
		return nil
	}
	module, name := w.cfg[static(inst)], rest[0]+"."+rest[1]
	if module == nil {
		return nil
	}
	w.reads, w.seen, w.through = map[footprint.Key]bool{}, map[string]bool{}, true
	w.follow(inst, name, module.Symbols[name])
	return slices.Sorted(maps.Keys(w.reads))
}

func (w *walker) follow(inst []string, key string, sym *Symbol) {
	visit := strings.Join(inst, ".") + "\x00" + key
	if sym == nil || w.seen[visit] {
		return
	}
	w.seen[visit] = true
	for _, f := range sym.Files {
		w.reads[footprint.File(f)] = true
	}
	for _, r := range sym.Refs {
		w.ref(inst, r)
	}
}

func isIndex(path []string) bool { return len(path) > 0 && strings.HasPrefix(path[0], "[") }

func (w *walker) ref(inst []string, r Ref) {
	path := static(inst)
	module := w.cfg[path]
	if module == nil || len(r.Path) == 0 {
		return
	}
	name, rest := r.Path[0], r.Path[1:]
	if r.Root == "each" && name == "value" {
		w.each = true
	}
	switch r.Root {
	case "local":
		if sym := module.Symbols["local."+name]; sym != nil {
			w.reads[footprint.Symbol(path, "local."+name)] = true
			w.follow(inst, "local."+name, sym)
		}
	case "var":
		if module.Symbols["var."+name] == nil {
			return
		}
		w.reads[footprint.Symbol(path, "var."+name)] = true
		if len(inst) == 0 {
			return // set from outside the configuration
		}
		parent := inst[:len(inst)-1]
		call, _, _ := strings.Cut(inst[len(inst)-1], "[")
		if p := w.cfg[static(parent)]; p != nil && p.Symbols[call] != nil {
			w.follow(parent, call+" "+name, p.Symbols[call].Args[name])
			if w.through {
				// each.value and count.index in the argument come from
				// the for_each and count of the call.
				w.follow(parent, call, p.Symbols[call])
			}
		}
	case "data":
		if len(rest) == 0 {
			return
		}
		if key := "data." + name + "." + rest[0]; module.Symbols[key] != nil {
			// A data source is evaluated like an expression: follow its arguments.
			w.reads[footprint.Symbol(path, key)] = true
			w.data = true
			if name == "external" {
				w.external = strings.TrimPrefix(path+"."+key, ".")
			}
			w.follow(inst, key, module.Symbols[key])
		}
	case "module":
		call := module.Symbols["module."+name]
		if call == nil {
			return
		}
		w.follow(inst, "module."+name, call) // count and for_each
		var children [][]string
		if isIndex(rest) {
			children, rest = [][]string{append(slices.Clone(inst), "module."+name+rest[0])}, rest[1:]
		} else {
			prefix := strings.TrimPrefix(strings.Join(inst, ".")+".module."+name, ".")
			for known := range w.known {
				if tail, ok := strings.CutPrefix(known, prefix); ok && (tail == "" || tail[0] == '[') {
					if steps, _, err := splitAddress(known); err == nil && len(steps) == len(inst)+1 {
						children = append(children, steps)
					}
				}
			}
			if children == nil { // no resources, but its outputs may read others
				children = [][]string{append(slices.Clone(inst), "module."+name)}
			}
		}
		for _, child := range children {
			childModule := w.cfg[static(child)]
			if childModule == nil {
				continue
			}
			for key, sym := range childModule.Symbols {
				if strings.HasPrefix(key, "output.") && (len(rest) == 0 || key == "output."+rest[0]) {
					w.reads[footprint.Symbol(static(child), key)] = true
					w.follow(child, key, sym)
				}
			}
		}
	default:
		if module.Symbols[r.Root+"."+name] == nil {
			return // not a resource: a loop variable, each.key, path.module, …
		}
		if w.through {
			w.follow(inst, r.Root+"."+name, module.Symbols[r.Root+"."+name])
		}
		address := strings.TrimPrefix(strings.Join(inst, ".")+"."+r.Root+"."+name, ".")
		if isIndex(rest) {
			address, rest = address+rest[0], rest[1:]
		}
		if len(rest) == 0 {
			w.reads[footprint.Addr(address)] = true
			return
		}
		attribute := rest[0]
		for _, step := range rest[1:] {
			if !strings.HasPrefix(step, "[") {
				attribute += "."
			}
			attribute += step
		}
		w.reads[footprint.AddrAttr(address, attribute)] = true
	}
}

// OutputTargets returns the resources that the root outputs depending on the
// written addresses read. A plan limited to them, without refresh, brings those
// outputs up to date (DESIGN.md 13.7). instances are the addresses in the
// state.
func OutputTargets(cfg Config, instances, written []string) ([]string, error) {
	var claims []footprint.Claim
	for _, address := range written {
		claims = append(claims, footprint.Claim{Key: footprint.Addr(address), Mode: footprint.Write})
	}
	writes, err := footprint.New(claims)
	if err != nil {
		return nil, err
	}
	w := walker{cfg: cfg, known: map[string]bool{}}
	for _, address := range instances {
		inst, _, err := splitAddress(address)
		if err != nil {
			return nil, err
		}
		for i := range inst {
			w.known[strings.Join(inst[:i+1], ".")] = true
		}
	}
	targets := map[string]bool{}
	root := cmp.Or(cfg[""], &Module{})
	for key, sym := range root.Symbols {
		if !strings.HasPrefix(key, "output.") {
			continue
		}
		w.reads, w.seen = map[footprint.Key]bool{}, map[string]bool{}
		w.follow(nil, key, sym)
		var reads []footprint.Claim
		for k := range w.reads {
			reads = append(reads, footprint.Claim{Key: k, Mode: footprint.Read})
		}
		reading, err := footprint.New(reads)
		if err != nil {
			return nil, err
		}
		if len(footprint.Conflicts(reading, writes)) == 0 {
			continue
		}
		for k := range w.reads {
			if address, ok := strings.CutPrefix(string(k), "addr:"); ok {
				address, _, _ = strings.Cut(address, "#")
				targets[address] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(targets)), nil
}
