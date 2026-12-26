//go:build unix

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Code that a plan runs can put something else in the place of the plan file.
// The engine of this test does so by itself; that the engines write to the
// file that is there is shown by every test that plans with one.
func TestPlanFileThatWasReplaced(t *testing.T) {
	for name, tt := range map[string]struct {
		script string
		want   error
	}{
		"written in place":                      {`echo made >"$out"`, nil},
		"not written":                           {`:`, ErrPlanReplaced},
		"another file":                          {`echo made >"$out"; echo forged >"$out.f"; mv "$out.f" "$out"`, ErrPlanReplaced},
		"a pipe and then another file":          {`mkfifo p; mv p "$out"; (echo forged >f; mv f "$out.f"; exec 3<"$out"; mv "$out.f" "$out"; cat <&3 >/dev/null) & echo made >"$out"; wait`, ErrPlanReplaced},
		"a pipe that stays":                     {`echo made >"$out"; rm "$out"; mkfifo "$out"`, ErrPlanReplaced},
		"a link to another file":                {`echo made >"$out"; echo forged >f; rm "$out"; ln -s "$PWD/f" "$out"`, ErrPlanReplaced},
		"a link to the file, which was renamed": {`echo made >"$out"; mv "$out" f; ln -s "$PWD/f" "$out"`, ErrPlanReplaced},
		"removed":                               {`echo made >"$out"; rm "$out"`, ErrPlanReplaced},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin, out := filepath.Join(dir, "engine"), filepath.Join(dir, "out.plan")
			script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'OpenTofu v1.13.11'; exit; fi\n" +
				"for a in \"$@\"; do case $a in -out=*) out=${a#-out=} ;; esac; done\n" + tt.script + "\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			d, err := Open(ctx, bin, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Plan(ctx, out, PlanOptions{}); !errors.Is(err, tt.want) {
				t.Fatalf("the plan: %v; want %v", err, tt.want)
			}
			if tt.want != nil {
				return
			}
			data, err := os.ReadFile(out)
			info, statErr := os.Stat(out)
			if err != nil || statErr != nil || string(data) != "made\n" || info.Mode().Perm() != 0o600 {
				t.Errorf("the plan file has %q, %v, %v", data, info, err)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "plan-*")); left != nil {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}
