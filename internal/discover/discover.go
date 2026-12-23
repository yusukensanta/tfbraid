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

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// maxFiles is the number of changed files up to which each gets its own key.
const maxFiles = 200

// Delta is what the head configuration plans beyond the base configuration,
// from the same state.
type Delta struct {
	// Targets are the addresses with a change that the base plan lacks.
	Targets []string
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
	// Origin is "diff" for a change that this configuration change causes,
	// "pending" for one that the base configuration already plans, and "drift"
	// for one that appeared when the real objects were read.
	Origin string
	// Changed are the top-level attributes that an update changes.
	Changed []string
	Change  *tfjson.Change
	// Opaque reports that the apply of this write can do what no plan shows,
	// because the resource has a provisioner or triggers an action. Such a
	// write cannot be undone (DESIGN.md 13.4, 13.8).
	Opaque bool
}

// Result is the footprint of a change.
type Result struct {
	Writes []Write
	Claims []footprint.Claim
	// Drift are the addresses in range whose real object differs from the
	// state.
	Drift []string
	// Unforeseen are the addresses that the plan with refresh changes and the
	// head plan without refresh does not: something that the plans read has
	// changed since they were made.
	Unforeseen []string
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
	// Drifted are the addresses whose real object an earlier round of planning
	// found to differ from the state, before the plans were made again from
	// what was read (DESIGN.md 13.1 step 5). The base plan then has the change
	// that brings such an object back, and it is a "drift" write all the same.
	Drifted []string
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
		return "", fmt.Errorf("%s: unsupported actions %v", rc.Address, a)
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
	for key, rc := range after {
		if b, ok := before[key]; ok && sameChange(b.Change, rc.Change) {
			continue // planned without this change, too
		}
		if !slices.Contains(d.Targets, rc.Address) {
			d.Targets = append(d.Targets, rc.Address)
		}
	}
	slices.Sort(d.Targets)
	return d, nil
}

// exclusive says why a change cannot run beside any other, or returns "". These
// are the changes whose effect on other resources is not analysed.
func exclusive(in Input) string {
	for _, rc := range managed(in.Head) {
		if rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address {
			// While a move is pending, plans limited by -target fail.
			return fmt.Sprintf("%s moves to %s", rc.PreviousAddress, rc.Address)
		}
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
			a, err := action(rc)
			if err != nil {
				return res, err
			}
			if a == "" {
				continue
			}
			w := Write{
				Address: rc.Address, Deposed: rc.DeposedKey, Type: rc.Type, Provider: rc.ProviderName,
				Action: a, Origin: "drift", Change: rc.Change,
			}
			if slices.Contains(in.Delta.Targets, rc.Address) {
				w.Origin = "diff"
			} else if _, ok := pending[id(rc)]; ok && !slices.Contains(in.Drifted, rc.Address) {
				w.Origin = "pending"
			}
			if _, ok := foreseen[id(rc)]; !ok {
				res.Unforeseen = append(res.Unforeseen, rc.Address)
			}
			if a == "update" {
				w.Changed = changedAttributes(rc.Change)
			}
			why, err := opaqueWrite(in, w)
			if err != nil {
				return res, err
			}
			if w.Opaque = why != ""; w.Opaque {
				opaque = append(opaque, why)
			}
			res.Writes = append(res.Writes, w)
			claims.write(footprint.Addr(rc.Address), w.Changed, w.Origin+": "+a)
		}
		for _, rc := range in.Final.ResourceDrift {
			res.Drift = append(res.Drift, rc.Address)
		}
		slices.Sort(res.Drift)
		res.Drift = slices.Compact(res.Drift)
		slices.Sort(res.Unforeseen)
		res.Unforeseen = slices.Compact(res.Unforeseen)
	}
	slices.SortFunc(res.Writes, func(a, b Write) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.Deposed, b.Deposed))
	})

	instances := map[string][]string{} // static module path + NUL + resource -> addresses
	w := walker{cfg: in.HeadConfig, known: map[string]bool{}}
	for _, rc := range managed(in.Head) {
		inst, rest, err := splitAddress(rc.Address)
		if err != nil {
			return res, err
		}
		for i := range inst {
			w.known[strings.Join(inst[:i+1], ".")] = true
		}
		key := static(inst) + "\x00" + strings.Join(rest[:min(2, len(rest))], ".")
		instances[key] = append(instances[key], rc.Address)
	}

	// Definitions that differ between the two configurations.
	for _, path := range slices.Sorted(maps.Keys(union(in.BaseConfig, in.HeadConfig))) {
		base, head := cmp.Or(in.BaseConfig[path], &Module{}), cmp.Or(in.HeadConfig[path], &Module{})
		for _, key := range slices.Sorted(maps.Keys(union(base.Symbols, head.Symbols))) {
			b, h := base.Symbols[key], head.Symbols[key]
			differs := b == nil || h == nil || b.Digest != h.Digest
			kind, name, _ := strings.Cut(key, ".")
			switch kind {
			case "local", "var", "output", "data":
				if differs {
					claims.write(footprint.Symbol(path, key), nil, "definition changed")
				}
			case "module":
				child := strings.TrimPrefix(path+".module."+name, ".")
				if differs {
					claims.write(footprint.Symbol(path, key), nil, "module call changed")
					continue
				}
				for _, arg := range slices.Sorted(maps.Keys(union(b.Args, h.Args))) {
					if x, y := b.Args[arg], h.Args[arg]; x == nil || y == nil || x.Digest != y.Digest {
						claims.write(footprint.Symbol(child, "var."+arg), nil, "module argument changed")
					}
				}
			default: // a resource block
				if differs {
					// Even if the plan changes nothing, other transactions
					// have planned with the old definition.
					for _, address := range instances[path+"\x00"+key] {
						if _, planned := claims[claimID{footprint.Addr(address), footprint.Write}]; !planned {
							claims.write(footprint.Addr(address), nil, "definition changed")
						}
					}
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(union(variables(in.Base), variables(in.Head)))) {
		if !reflect.DeepEqual(variables(in.Base)[name], variables(in.Head)[name]) {
			claims.write(footprint.Symbol("", "var."+name), nil, "value changed")
		}
	}
	files := 0
	for _, file := range in.ChangedFiles {
		if !isConfig(file) {
			files++
			claims.write(footprint.File(file), nil, "file changed")
		}
	}
	if files > maxFiles {
		maps.DeleteFunc(claims, func(c claimID, _ footprint.Claim) bool { return strings.HasPrefix(string(c.key), "cfg:file:") })
		claims.write(footprint.File(""), nil, fmt.Sprintf("%d files changed", files))
	}

	// The real objects that the writes touch (13.5, layer 1). A change that
	// holds the whole state needs no such claims.
	whole := in.Delta.Exclusive
	if whole == "" {
		whole = realKeys(in, &w, res.Writes, claims)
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
	}
	res.Claims = claims.sorted()
	return res, nil
}

// Stale returns the addresses which show that the plans without refresh were
// made from values that are out of date (DESIGN.md 13.1 step 5): those whose
// real object differs from the state and which the footprint names, for reading
// or for writing, and those with a change that only the plan with refresh has.
// What these plans gave may then be incomplete, because another resource can
// change with the new values.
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
func realKeys(in Input, w *walker, writes []Write, claims claimSet) string {
	var whole []string
	for _, write := range writes {
		found, why := in.Policy.Keys(verify.Change{
			Address: write.Address, Type: write.Type, Provider: write.Provider,
			Before: write.Change.Before, After: write.Change.After, AfterUnknown: write.Change.AfterUnknown,
			BeforeSensitive: write.Change.BeforeSensitive, AfterSensitive: write.Change.AfterSensitive,
			OwnCreate: func(attribute string) bool { return w.ownCreate(in.Final, write.Address, attribute) },
			Generated: func(attribute string) bool { return w.unset(write.Address, attribute) },
		})
		if why != "" {
			whole = append(whole, why)
			continue
		}
		for _, c := range found {
			claims.add(c)
		}
	}
	if len(whole) == 0 {
		return ""
	}
	slices.Sort(whole)
	whole = slices.Compact(whole)
	if more := len(whole) - 1; more > 0 {
		return fmt.Sprintf("%s, and %d more", whole[0], more)
	}
	return whole[0]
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
// plan does not know, comes only from resources that the plan creates. Then
// it names an object that nobody else can refer to yet (13.5). attribute is a
// path as the policy writes it; where the value comes from is asked of the
// whole argument or block that the path starts with, which can only find
// more sources.
//
// The answer is yes only if the expression reads at least one resource that
// the plan creates, and nothing that could make the value unknown otherwise:
// no resource that the plan changes in another way, none that the plan does
// not show, no data source, and no each.value. A resource that the plan
// leaves alone is fine, since all of its values are known. An argument that
// the configuration does not set is filled in by the provider, with an object
// of its choice: that gives no.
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
	if old, ok := s[id]; ok {
		changed, reason = nil, old.Reason+"; "+reason
	}
	s[id] = footprint.Claim{Key: key, Mode: footprint.Write, Changed: changed, Reason: reason}
}

// add adds a claim in any mode. A second read or shared change of one key
// says nothing new.
func (s claimSet) add(c footprint.Claim) {
	if c.Mode == footprint.Write {
		s.write(c.Key, c.Changed, c.Reason)
	} else if _, ok := s[claimID{c.Key, c.Mode}]; !ok {
		s[claimID{c.Key, c.Mode}] = c
	}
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
