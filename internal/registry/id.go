package registry

import (
	"slices"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// maxID is more than the 26 characters of the IDs that tfbraid makes.
const maxID = 40

// ValidID reports whether a text has the form of the ID of a transaction:
// letters and digits, as every version of tfbraid makes them. Both stores
// check the IDs that they read and those that they are asked for.
func ValidID(id string) bool {
	if id == "" || len(id) > maxID {
		return false
	}
	for _, c := range []byte(id) {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// CheckIDs says which of some texts is not the ID of a transaction.
func CheckIDs(ids ...string) error {
	for _, id := range ids {
		if !ValidID(id) {
			return errtext.Errorf("%s does not have the form of the ID of a transaction", errtext.Name(id))
		}
	}
	return nil
}

// CheckForm says whether every ID in the record of a transaction has the form
// of one, and whether its status is known.
func (tx Tx) CheckForm() error {
	if err := CheckIDs(tx.ID); err != nil {
		return err
	}
	if tx.Reverts != "" {
		if err := CheckIDs(tx.Reverts); err != nil {
			return err
		}
	}
	if !slices.Contains(statuses, tx.Status) {
		return errtext.Errorf("transaction %s has the status %s, which this tfbraid does not know", tx.ID, errtext.Name(tx.Status))
	}
	return nil
}

// CheckForm says the same of a registry. A store refuses to give or to take
// one that has another form.
func (reg Registry) CheckForm() error {
	var ids []string
	for _, tx := range reg.Txs {
		if err := tx.CheckForm(); err != nil {
			return err
		}
	}
	for _, t := range reg.Tickets {
		ids = append(ids, t.TxID)
	}
	if reg.ForgottenBase != (Landing{}) {
		ids = append(ids, reg.ForgottenBase.TxID)
	}
	for _, c := range reg.ModeChanges {
		if c.Drift != nil {
			ids = slices.Concat(ids, c.Drift.Causes)
		}
	}
	return CheckIDs(ids...)
}
