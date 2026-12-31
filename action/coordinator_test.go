//go:build !windows

package action

import (
	"strings"
	"testing"
)

// The coordinator goes to tfbraid as it is given. One in a file is no use on a
// runner that is thrown away, and the warning names what is.
func TestCoordinatorOfTheAction(t *testing.T) {
	t.Parallel()
	for where, warns := range map[string]bool{"s3://bucket/prefix": false, "gcs://bucket/prefix": false, "azblob://account/container/prefix": false, "postgres://db.example.com/infra/tfbraid_prod": false, "sqlite:/tmp/log.db": true} {
		a := newAction(t, "plan")
		a.env["RUNNER_ENVIRONMENT"], a.env["INPUT_COORDINATOR"] = "github-hosted", where
		out, code := a.run()
		if code != 0 || !strings.Contains(a.read("args"), "-coordinator "+where) {
			t.Errorf("%s: exit code %d, %s\n%s", where, code, a.read("args"), out)
		}
		if got := strings.Contains(out, "use s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, or postgres://host:port/database/schema"); got != warns {
			t.Errorf("%s: a warning: %t\n%s", where, got, out)
		}
	}
}
