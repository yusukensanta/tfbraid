package registry

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// ModeVersion is the version of a registry that has a record of its mode
// (Registry.ModeChanges, DESIGN.md 13.9). tfbraid up to v0.2.8 does not know
// the field: it would drop it whenever it writes the registry, and would not
// obey it. It refuses this version. The first switch to strict mode raises the
// version, and nothing lowers it: the record outlives a switch back.
const ModeVersion = 4

// Mode says how much may run side by side (DESIGN.md 13.2, 13.9).
type Mode string

const (
	Aggressive Mode = "aggressive"
	Strict     Mode = "strict" // a shared change is reserved as an exclusive write
)

// ModeChange is one switch of the stored mode: who made it, when, and why.
type ModeChange struct {
	To Mode      `json:"to"`
	At time.Time `json:"at"`
	// Seq is the log position of the switch. After a switch to aggressive,
	// only what released later counts for the next one to strict.
	Seq   int64 `json:"seq"`
	Actor Actor `json:"actor"`
	// Reason is what a person gave for switching back.
	Reason string `json:"reason,omitempty"`
	// Drift is what a switch to strict was made for.
	Drift *DriftCount `json:"drift,omitempty"`
}

// DriftCount is what the drift repair rate is computed from (DESIGN.md 13.9).
type DriftCount struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Landed are the changes that landed, and Drifted those of them that a
	// verification names as the cause of a difference.
	Landed  int `json:"landed"`
	Drifted int `json:"drifted"`
	// Missing are the log positions whose transaction the history has lost.
	// They are in neither of the two.
	Missing int `json:"missing"`
	// Causes are the IDs of the first few of the drifted ones.
	Causes []string `json:"causes,omitempty"`
}

// maxModeChanges is how many switches the registry remembers, and maxReason
// and maxActor how many characters a reason and a name may have: every command reads all of it.
const (
	maxModeChanges = 20
	maxReason      = 200
	maxActor       = 100
)

// Mode returns the stored mode. What cannot be read as one is an error and
// never aggressive: that would switch a safety net off without a word.
func (reg Registry) Mode() (Mode, error) {
	n := len(reg.ModeChanges)
	if (n > 0) != (reg.Version >= ModeVersion) {
		return "", fmt.Errorf("the stored mode cannot be read: a registry of format %d with %d switches of the mode was not written by tfbraid", reg.Version, n)
	}
	for _, c := range reg.ModeChanges {
		if c.To != Aggressive && c.To != Strict {
			return "", errtext.Errorf("the stored mode cannot be read: %q is not one of %s, %s", errtext.Name(c.To), Aggressive, Strict)
		}
	}
	if n == 0 {
		return Aggressive, nil
	}
	return reg.ModeChanges[n-1].To, nil
}

// CountFrom returns the log position after which landed transactions count for
// a switch to strict mode: that of the last switch back, else 0.
func (reg Registry) CountFrom() int64 {
	for _, c := range slices.Backward(reg.ModeChanges) {
		if c.To == Aggressive {
			return c.Seq
		}
	}
	return 0
}

// ErrNotAPerson is what everything says that refuses to switch strict mode
// off for another actor than a person: the command, before it opens the
// coordinator, and SwitchMode, for whoever calls it.
var ErrNotAPerson = errors.New("only a person switches strict mode off: the actor has to be human:name")

// MaySwitchBack says whether actor may switch strict mode off: a person with
// a name, and nobody else (ErrNotAPerson). An agent or the system is refused
// whatever it is called. What the registry has recorded is not asked: a
// switch that an older version or another program recorded for another kind
// is read as it is (Mode).
func MaySwitchBack(actor Actor) error {
	if actor.Kind != "human" || actor.Name == "" {
		return ErrNotAPerson
	}
	return nil
}

// SwitchMode records a switch of the stored mode at the current position of
// the log. Only a person switches back to aggressive, and says why
// (MaySwitchBack). Strict mode is switched on by whoever finds the reason for
// it, which is reconcile: that way is the safe one.
func SwitchMode(reg Registry, change ModeChange) (Registry, error) {
	now, err := reg.Mode()
	switch {
	case err != nil:
		return reg, err
	case change.To != Aggressive && change.To != Strict:
		return reg, errtext.Errorf("unknown mode %q", errtext.Name(change.To))
	case change.To == now:
		return reg, fmt.Errorf("the mode is %s already", now)
	case change.To == Aggressive && MaySwitchBack(change.Actor) != nil:
		return reg, MaySwitchBack(change.Actor)
	case !slices.Contains(ActorKinds, change.Actor.Kind) || change.Actor.Name == "":
		return reg, fmt.Errorf("invalid actor %q", change.Actor.Kind+":"+change.Actor.Name)
	case oneLine(change.Actor.Name, maxActor) != nil:
		return reg, fmt.Errorf("the name of the actor %w", oneLine(change.Actor.Name, maxActor))
	case change.To == Aggressive:
		if err := CheckReason(change.Reason); err != nil {
			return reg, err
		}
	}
	change.Seq = reg.Seq
	all := append(slices.Clone(reg.ModeChanges), change)
	reg.ModeChanges = all[max(0, len(all)-maxModeChanges):]
	reg.Version = max(reg.Version, ModeVersion)
	return reg, nil
}

// CheckReason says why a text cannot be the reason of a switch. It is printed
// in logs and reports, so it is one line of printable characters.
func CheckReason(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("a reason is required")
	}
	if err := oneLine(reason, maxReason); err != nil {
		return fmt.Errorf("the reason %w", err)
	}
	return nil
}

// oneLine says what is wrong with a text that is kept in the registry and
// printed with it.
func oneLine(text string, most int) error {
	switch {
	case !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }):
		return errors.New("must be one line without control characters")
	case utf8.RuneCountInString(text) > most:
		return fmt.Errorf("must have at most %d characters", most)
	}
	return nil
}

// exclusive returns the claims as strict mode reserves them: a shared change
// is an exclusive write. A key that the transaction holds as a shared change
// already stays one. Others may hold it in the same way from before the
// switch, and two transactions that failed part way and both had to give that
// up for an exclusive claim would wait for each other for ever.
func exclusive(claims, held []footprint.Claim) []footprint.Claim {
	shared := map[footprint.Key]bool{}
	for _, c := range held {
		shared[c.Key] = shared[c.Key] || c.Mode == footprint.Change
	}
	out := slices.Clone(claims)
	for i, c := range out {
		if c.Mode == footprint.Change && !shared[c.Key] {
			out[i].Mode = footprint.Write
		}
	}
	return out
}
