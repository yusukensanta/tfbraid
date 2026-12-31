package release

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The release workflow builds in jobs that only read, and publishes in one job
// of its own, which runs for a tag only and takes what the others built
// (CONTRIBUTING.md, "Releases").

type releaseJob struct {
	Needs       any
	If          string
	Uses        string
	Permissions map[string]string
	Steps       []struct {
		Uses, Run string
		With      map[string]string
	}
}

// What a step does that makes something, and what a step does that gives
// something out.
var (
	builds    = regexp.MustCompile(`\bgo build\b|\bdocker (buildx )?build\b`)
	publishes = regexp.MustCompile(`\bgh release\b|\bdocker login\b|\bskopeo login\b|--push\b|\bdocker push\b`)
)

const (
	attest     = "actions/attest-build-provenance@"
	pushScript = `release/push-image.sh "$RUNNER_TEMP/image.tar" "$DIGEST" "$IMAGE" $tags`
)

func TestOneJobOfTheReleasePublishes(t *testing.T) {
	var workflow struct {
		Permissions map[string]string
		Jobs        map[string]releaseJob
	}
	readYAML(t, filepath.Join("..", ".github", "workflows", "release.yml"), &workflow)
	if !maps.Equal(workflow.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("the permissions of the workflow are %v, want contents: read alone", workflow.Permissions)
	}
	if got, want := slices.Sorted(maps.Keys(workflow.Jobs)), []string{"binaries", "fresh", "image", "publish", "verify"}; !slices.Equal(got, want) {
		t.Fatalf("the jobs are %v, want %v: say here what a new one may", got, want)
	}
	for name, job := range workflow.Jobs {
		if name == "publish" {
			continue
		}
		// With none of its own, a job has those of the workflow.
		if job.Permissions != nil {
			t.Errorf("the job %s has permissions of its own, %v, and is to have those of the workflow", name, job.Permissions)
		}
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, attest) || publishes.MatchString(step.Run) || strings.Contains(step.Run, "$IMAGE") {
				t.Errorf("the job %s publishes, in the step %q", name, step.Uses+step.Run)
			}
		}
	}

	publish := workflow.Jobs["publish"]
	want := map[string]string{"contents": "write", "packages": "write", "id-token": "write", "attestations": "write"}
	if !maps.Equal(publish.Permissions, want) {
		t.Errorf("the permissions of publish are %v, want %v", publish.Permissions, want)
	}
	if !strings.HasPrefix(publish.If, "github.ref_type == 'tag' && ") || strings.Contains(publish.If, "||") || strings.Contains(publish.If, "always()") {
		t.Errorf("publish runs if %q, and is to run for a tag only, and after jobs that passed", publish.If)
	}
	needs, _ := publish.Needs.([]any)
	if len(needs) != 2 || !slices.Contains(needs, any("binaries")) || !slices.Contains(needs, any("image")) {
		t.Errorf("publish needs %v, want binaries and image", publish.Needs)
	}
	taken := map[string]bool{}
	attested, released, pushed, comparedArchives := 0, false, false, false
	for _, step := range publish.Steps {
		if builds.MatchString(step.Run) || strings.HasPrefix(step.Uses, setupGo) || strings.HasPrefix(step.Uses, "docker/") {
			t.Errorf("publish builds, in the step %q", step.Uses+step.Run)
		}
		if strings.HasPrefix(step.Uses, "actions/download-artifact@") {
			taken[step.With["name"]] = true
		}
		comparedArchives = comparedArchives || strings.Contains(step.Run, `test "$(sha256sum < dist/checksums.txt | cut -d' ' -f1)" = "$CHECKSUMS"`) &&
			strings.Contains(step.Run, "(cd dist && sha256sum -c checksums.txt)")
		if strings.HasPrefix(step.Uses, attest) {
			attested++
			if !comparedArchives {
				t.Error("publish attests before it has compared the archives with what was built")
			}
			if step.With["subject-path"] == "" && step.With["subject-digest"] != "${{ needs.image.outputs.digest }}" {
				t.Errorf("publish attests %v, and not the archives or the image that was built", step.With)
			}
		}
		if strings.Contains(step.Run, "push-image.sh") {
			pushed = true
			if !strings.Contains(step.Run, pushScript) {
				t.Errorf("publish pushes the image with\n%s\nand not with %s", step.Run, pushScript)
			}
		}
		if strings.Contains(step.Run, "gh release create") {
			released = true
			if !comparedArchives || !pushed || attested != 2 {
				t.Error("publish makes the release before all else is done")
			}
		}
	}
	if !taken["binaries"] || !taken["image"] || len(taken) != 2 {
		t.Errorf("publish takes the artifacts %v, want binaries and image", taken)
	}
	if attested != 2 || !pushed || !released {
		t.Errorf("publish: %d attestations, image pushed: %v, release made: %v", attested, pushed, released)
	}

	// What publish takes is what the two jobs hand over, and they name it.
	for name, output := range map[string]string{"binaries": "checksums", "image": "digest"} {
		var handed struct {
			Jobs map[string]struct {
				Outputs map[string]string
				Steps   []struct {
					Uses string
					With map[string]string
				}
			}
		}
		readYAML(t, filepath.Join("..", ".github", "workflows", "release.yml"), &handed)
		job := handed.Jobs[name]
		if job.Outputs[output] != "${{ steps.build.outputs."+output+" }}" {
			t.Errorf("the job %s names %q as %s", name, job.Outputs[output], output)
		}
		uploads := 0
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && step.With["name"] == name {
				uploads++
			}
		}
		if uploads != 1 {
			t.Errorf("the job %s uploads the artifact %s %d times", name, name, uploads)
		}
	}
}
