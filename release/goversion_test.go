package release

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// One place names the version of Go: the line "toolchain" of go.mod. The
// binaries of a release, its image, and the tests are built with it
// (CONTRIBUTING.md, "The version of Go").

const (
	setupGo  = "actions/setup-go@"
	checkout = "actions/checkout@"
	// What says in a step that Go is the one of go.mod, in release.yml and in
	// the Dockerfile.
	sameGo = `test "$(go env GOVERSION)" = "$(sed -n 's/^toolchain //p' go.mod)"`
)

var (
	toolchainLine = regexp.MustCompile(`(?m)^toolchain go(\S+)$`)
	goLine        = regexp.MustCompile(`(?m)^go (\S+)$`)
	// A release of Go, and no candidate for one.
	exactGo = regexp.MustCompile(`^1\.(\d+)\.(\d+)$`)
	// The image of Go by its tag, without the digest that follows it.
	goImage = regexp.MustCompile(`\bgolang(:[^\s@]*)?`)
	// An image by its tag and its digest, as "alpine:3.25@sha256:" and 64
	// digits.
	pinnedImage = regexp.MustCompile(`^[a-z0-9./-]+:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$`)
)

// The one job that sets up another Go on purpose: the action must leave it
// alone, so it is not the one of go.mod.
var otherGo = map[string]bool{"verify.yml/action-release": true}

type goStep struct {
	Uses, Run string
	With      map[string]string
}

// pinnedGo is the version that go.mod names, as "1.27.5".
func pinnedGo(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	found := toolchainLine.FindAllStringSubmatch(string(data), -1)
	if len(found) != 1 {
		t.Fatalf("go.mod has %d lines that name a toolchain, and needs one", len(found))
	}
	return found[0][1]
}

func TestGoModNamesOneReleaseOfGo(t *testing.T) {
	version := pinnedGo(t)
	pinned := exactGo.FindStringSubmatch(version)
	if pinned == nil {
		t.Fatalf("the toolchain of go.mod is %q, and not a release 1.N.M", version)
	}
	data, err := os.ReadFile(filepath.Join("..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	// The line "go" is the oldest Go that compiles the code. Go refuses one
	// that is newer than the toolchain.
	language := goLine.FindStringSubmatch(string(data))
	if language == nil || exactGo.FindStringSubmatch(language[1]) == nil {
		t.Fatalf("the line go of go.mod: %q", language)
	}
}

func TestWorkflowsTakeGoFromGoMod(t *testing.T) {
	version := pinnedGo(t)
	files, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	setUp := map[string]int{}
	for _, file := range files {
		name := filepath.Base(file)
		var workflow struct {
			Jobs map[string]struct{ Steps []goStep }
		}
		readYAML(t, file, &workflow)
		for job, j := range workflow.Jobs {
			id := name + "/" + job
			hasCode := false
			for _, step := range j.Steps {
				hasCode = hasCode || strings.HasPrefix(step.Uses, checkout)
				if !strings.HasPrefix(step.Uses, setupGo) {
					continue
				}
				setUp[name]++
				if otherGo[id] {
					if other := step.With["go-version"]; other == "" || strings.HasPrefix(version, other) || step.With["go-version-file"] != "" {
						t.Errorf("%s: sets up Go %q, which is to be another than %s of go.mod", id, other, version)
					}
					continue
				}
				if step.With["go-version"] != "" || step.With["go-version-file"] != "go.mod" {
					t.Errorf("%s: sets up Go with %v, and not with go-version-file: go.mod", id, step.With)
				}
				if !hasCode {
					t.Errorf("%s: sets up Go before the checkout, so without go.mod", id)
				}
			}
		}
	}
	for _, name := range []string{"ci.yml", "verify.yml", "release.yml"} {
		if setUp[name] == 0 {
			t.Errorf("%s sets up no Go: has the step another name now?", name)
		}
	}
	for id := range otherGo {
		if name, _, _ := strings.Cut(id, "/"); setUp[name] == 0 {
			t.Errorf("%s is not there any more", id)
		}
	}

	// The action builds from its own source, where its go.mod is.
	var action struct {
		Runs struct{ Steps []goStep }
	}
	readYAML(t, filepath.Join("..", "action.yml"), &action)
	built := 0
	for _, step := range action.Runs.Steps {
		if !strings.HasPrefix(step.Uses, setupGo) {
			continue
		}
		built++
		if step.With["go-version"] != "" || step.With["go-version-file"] != "${{ github.action_path }}/go.mod" {
			t.Errorf("action.yml: sets up Go with %v", step.With)
		}
	}
	if built != 1 {
		t.Errorf("action.yml sets up Go %d times", built)
	}
}

// A Go that is newer than the one of go.mod builds without a word, so the release
// compares before it builds.
func TestReleaseComparesItsGoWithGoMod(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct{ Steps []goStep }
	}
	readYAML(t, filepath.Join("..", ".github", "workflows", "release.yml"), &workflow)
	builds := 0
	for job, j := range workflow.Jobs {
		compared := false
		for _, step := range j.Steps {
			compared = compared || strings.TrimSpace(step.Run) == sameGo
			if strings.Contains(step.Run, "go build") {
				builds++
				if !compared {
					t.Errorf("the job %s builds before it has compared its Go with go.mod", job)
				}
			}
		}
	}
	if builds == 0 {
		t.Error("the workflow builds nothing: has the step changed?")
	}
}

// What a release publishes is built without a cache. setup-go restores a
// build cache unless it is told not to (the input "cache" is true by default,
// in the action.yml of the commit that the workflows name), and a cache of the
// repository is written by other runs than the release. So every step of the
// release workflow that sets up Go turns it off, and nothing else of the
// workflow restores one.
func TestReleaseBuildsWithoutACache(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct{ Steps []goStep }
	}
	readYAML(t, filepath.Join("..", ".github", "workflows", "release.yml"), &workflow)
	if problems := cachedBuilds(workflow.Jobs); len(problems) > 0 {
		t.Error(strings.Join(problems, "\n"))
	}
	setUp := 0
	for _, j := range workflow.Jobs {
		for _, step := range j.Steps {
			if strings.HasPrefix(step.Uses, setupGo) {
				setUp++
			}
		}
	}
	if setUp == 0 {
		t.Error("the workflow sets up no Go: has the step another name now?")
	}

	// The check itself: the default, a cache that is asked for, and the
	// action that restores one.
	type jobs = map[string]struct{ Steps []goStep }
	for name, tt := range map[string]struct {
		step goStep
		bad  bool
	}{
		"turned off":       {goStep{Uses: setupGo + "0000 # v7", With: map[string]string{"go-version-file": "go.mod", "cache": "false"}}, false},
		"by default":       {goStep{Uses: setupGo + "0000 # v7", With: map[string]string{"go-version-file": "go.mod"}}, true},
		"asked for":        {goStep{Uses: setupGo + "0000 # v7", With: map[string]string{"cache": "true"}}, true},
		"the cache action": {goStep{Uses: "actions/cache@0000 # v5"}, true},
		"only restored":    {goStep{Uses: "actions/cache/restore@0000 # v5"}, true},
		"another action":   {goStep{Uses: checkout + "0000 # v7"}, false},
	} {
		got := cachedBuilds(jobs{"job": {Steps: []goStep{tt.step}}})
		if (len(got) > 0) != tt.bad {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// cachedBuilds says which steps of the jobs can bring a cache into a build.
func cachedBuilds(jobs map[string]struct{ Steps []goStep }) []string {
	var problems []string
	for job, j := range jobs {
		for _, step := range j.Steps {
			switch {
			case strings.HasPrefix(step.Uses, setupGo) && step.With["cache"] != "false":
				problems = append(problems, "the job "+job+" sets up Go without cache: false, so with the build cache of the repository")
			case strings.HasPrefix(step.Uses, "actions/cache@") || strings.HasPrefix(step.Uses, "actions/cache/"):
				problems = append(problems, "the job "+job+" restores a cache with "+step.Uses)
			}
		}
	}
	return problems
}

// A Dockerfile cannot read go.mod before the build starts, so it names the
// version again, and compares once go.mod is there.
func TestImageIsBuiltWithTheGoOfGoMod(t *testing.T) {
	version := pinnedGo(t)
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	want := "golang:" + version + "-alpine"
	images, compared, built := 0, false, false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "FROM "):
			for _, image := range goImage.FindAllString(line, -1) {
				images++
				if image != want {
					t.Errorf("the Dockerfile builds with %s, and go.mod names %s", image, want)
				}
			}
		case line == "RUN "+sameGo:
			compared = true
		case strings.Contains(line, "go build") || strings.Contains(line, "go install"):
			built = true
			if !compared {
				t.Error("the Dockerfile builds before it has compared its Go with go.mod")
			}
		}
	}
	if images != 1 {
		t.Errorf("the Dockerfile has %d images of Go, and one is expected", images)
	}
	if !built {
		t.Error("the Dockerfile builds nothing: has the line changed?")
	}
}

// A tag can be moved to another image. Every image that the Dockerfile
// starts from is named by its digest as well, and the tag stays, for the
// reader and for the test of the Go version (CONTRIBUTING.md, "What is
// downloaded").
func TestImagesOfTheDockerfileAreByDigest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	stages, images := map[string]bool{}, 0
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		fields = fields[1:]
		for len(fields) > 0 && strings.HasPrefix(fields[0], "--") {
			fields = fields[1:] // an option, as --platform
		}
		if len(fields) != 1 && (len(fields) != 3 || !strings.EqualFold(fields[1], "AS")) {
			t.Fatalf("the line %q is not FROM, an image, and at most AS and a name", strings.TrimSpace(line))
		}
		// An earlier stage, by its name, is no image of a registry.
		if image := fields[0]; !stages[image] {
			images++
			if !pinnedImage.MatchString(image) {
				t.Errorf("the Dockerfile starts from %s, which is not an image by its tag and its digest, as name:tag@sha256: and 64 digits", image)
			}
		}
		if len(fields) == 3 {
			stages[fields[2]] = true
		}
	}
	if images != 2 {
		t.Errorf("the Dockerfile starts from %d images, and two are expected: the one that builds and the one that is released", images)
	}
}

func readYAML(t *testing.T, file string, into any) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, into); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}
