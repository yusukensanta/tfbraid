//go:build unix

package tx

import "time"

func init() {
	killedAfterAsking = func(f *applyFixture, id string) {
		f.killedAt(crashRun{Op: "recover", Point: "recover:asked", TxID: id, Later: 10 * time.Minute})
	}
}
