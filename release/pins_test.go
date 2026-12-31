package release

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Everything that the build, the image, and the tests download is named by a
// version and by a commit, a digest, or a checksum, so that two builds of one
// commit fetch the same (CONTRIBUTING.md, "What is downloaded"). These tests
// read the Dockerfile, the workflows, action.yml, and the scripts that they
// run, and fail for a download without one. They know these forms:
//
//   - an action: owner/repository@<commit> # vX.Y.Z
//   - an image, of a service, of a container, of "docker run", of FROM, of the
//     emulator and of the builder that the release sets up:
//     name:tag@sha256:<digest>
//   - a package of Alpine: name=version-rN
//   - a program of Go that is no part of the module: "go install" or "go run"
//     of path@vX.Y.Z, after the module was compared with its checksum
//   - a file that curl or wget fetches from a named host: a script that
//     compares a checksum or verifies an attestation
//
// A command that installs in another way fails: add its form here with it.

var (
	// As e2e/pins.sh reads it.
	pinnedAction = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(/[A-Za-z0-9_./-]+)?@[0-9a-f]{40} # v[0-9]+\.[0-9]+\.[0-9]+$`)
	usesLine     = regexp.MustCompile(`^\s*(?:- )?uses:\s+(.*?)\s*$`)

	alpinePackage = regexp.MustCompile(`^[a-z0-9][a-z0-9+._-]*=[0-9][A-Za-z0-9._]*-r[0-9]+$`)
	apkAdd        = regexp.MustCompile(`\bapk\s+(?:--\S+\s+)*add\b`)
	// Programs that install what a registry has now.
	installer = regexp.MustCompile(`\b(apt-get|apt|dnf|yum|pip|pip3|pipx|npm|yarn|pnpm|gem|cargo|brew)\s+(?:-\S+\s+)*(install|add|i)\b`)

	goProgram  = regexp.MustCompile(`\bgo\s+(install|run)\s+(.*)`)
	exactGoMod = regexp.MustCompile(`^[A-Za-z0-9._~/-]+@v[0-9]+\.[0-9]+\.[0-9]+$`)
	// The checksum of a module, as go.sum and "go mod download -json" have it.
	moduleSum = regexp.MustCompile(`^h1:[A-Za-z0-9+/]{43}=$`)
	// What compares the module of the step with its checksum.
	sameModule = `test "$(go mod download -json "$MODULE" | jq -r .Sum)" = "$SUM"`

	dockerImage   = regexp.MustCompile(`\bdocker\s+(?:container\s+)?(run|pull|create)\s+(.*)`)
	dockerBuilder = regexp.MustCompile(`\bdocker\s+buildx\s+create\b(.*)`)
	dockerTag     = regexp.MustCompile(`\bdocker\s+(?:buildx\s+)?build\b(.*)`)
	fromLine      = regexp.MustCompile(`^FROM\s+(.*)`)
	// A file from a host that the line names. A host in a variable is the
	// API of GitHub or a server of the job itself.
	fetch     = regexp.MustCompile(`\b(curl|wget)\b.*https?://([A-Za-z0-9][A-Za-z0-9.-]*)`)
	compared  = regexp.MustCompile(`\bsha256sum\s+(-c|--check)\b|\bshasum\s+-a\s+256\s+(-c|--check)\b|\bgh attestation verify\b|\bsha256 <`)
	thisHost  = map[string]bool{"127.0.0.1": true, "localhost": true}
	valueFlag = map[string]bool{
		"-p": true, "--publish": true, "-v": true, "--volume": true, "-e": true, "--env": true,
		"--name": true, "--entrypoint": true, "--network": true, "--platform": true,
		"-w": true, "--workdir": true, "-u": true, "--user": true,
	}
)

// words splits a command at spaces that no quotes hold together, and drops
// the quotes.
func words(command string) []string {
	var out []string
	var word strings.Builder
	quote, has := rune(0), false
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, has = r, true
		case r == ' ' || r == '\t':
			if has {
				out = append(out, word.String())
			}
			word.Reset()
			has = false
		default:
			word.WriteRune(r)
			has = true
		}
	}
	if has {
		out = append(out, word.String())
	}
	return out
}

// commands are the lines of a script, each with the lines that a backslash
// joins to it, and without the comments.
func commands(script string) []string {
	var out []string
	joined := ""
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if joined == "" && strings.HasPrefix(line, "#") {
			continue
		}
		if rest, more := strings.CutSuffix(line, `\`); more {
			joined += rest + " "
			continue
		}
		if joined+line != "" {
			out = append(out, joined+line)
		}
		joined = ""
	}
	if joined != "" {
		out = append(out, joined)
	}
	return out
}

// until cuts a command where the next one starts.
func until(command string) string {
	for _, end := range []string{"&&", "||", ";", "|", ")", "<<"} {
		if at := strings.Index(command, end); at >= 0 {
			command = command[:at]
		}
	}
	return command
}

// builtHere are the images that a script builds and names itself, and the
// stages of its Dockerfiles: they come from no registry.
func builtHere(script string) map[string]bool {
	local := map[string]bool{}
	for _, command := range commands(script) {
		if found := dockerTag.FindStringSubmatch(command); found != nil {
			args := words(found[1])
			for i, arg := range args {
				if (arg == "--tag" || arg == "-t") && i+1 < len(args) && !strings.ContainsAny(args[i+1], "$/") {
					local[args[i+1]] = true
				}
			}
		}
		if found := fromLine.FindStringSubmatch(command); found != nil {
			if args := words(found[1]); len(args) >= 3 && strings.EqualFold(args[len(args)-2], "AS") {
				local[args[len(args)-1]] = true
			}
		}
	}
	return local
}

// unpinned says what a script downloads without a pin. env has the variables
// of its step, and local the images that need none.
func unpinned(script string, env map[string]string, local map[string]bool) []string {
	var problems []string
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	image := func(name, where string) {
		if !local[name] && !pinnedImage.MatchString(name) {
			bad("%s: the image %q is not by its tag and its digest, as name:tag@sha256: and 64 digits", where, name)
		}
	}
	all := commands(script)
	for at, command := range all {
		if found := fromLine.FindStringSubmatch(command); found != nil {
			args := words(found[1])
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				args = args[1:]
			}
			if len(args) == 0 {
				bad("%q names no image", command)
			} else {
				image(args[0], "FROM")
			}
		}
		if at := apkAdd.FindStringIndex(command); at != nil {
			packages := 0
			for _, arg := range words(until(command[at[1]:])) {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				packages++
				if !alpinePackage.MatchString(arg) {
					bad("apk add: the package %q is not by its version, as name=1.2.3-r0", arg)
				}
			}
			if packages == 0 {
				bad("%q names no package", command)
			}
		} else if found := installer.FindStringSubmatch(command); found != nil {
			bad("%q installs with %s, and this test knows no pin for it", command, found[1])
		}
		if found := goProgram.FindStringSubmatch(command); found != nil {
			args := words(until(found[2]))
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				args = args[1:]
			}
			// A path of the repository is no download.
			if len(args) == 0 || !strings.HasPrefix(args[0], ".") {
				problems = append(problems, unpinnedProgram(command, args, env, all[:at])...)
			}
		}
		if found := dockerImage.FindStringSubmatch(command); found != nil {
			args := words(found[2])
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				if valueFlag[args[0]] {
					args = args[1:]
				}
				if len(args) > 0 {
					args = args[1:]
				}
			}
			if len(args) == 0 {
				bad("%q names no image", command)
			} else {
				image(strings.TrimRight(args[0], ")"), "docker "+found[1])
			}
		}
		if found := dockerBuilder.FindStringSubmatch(command); found != nil {
			named := false
			for _, arg := range words(until(found[1])) {
				if name, ok := strings.CutPrefix(strings.TrimPrefix(arg, "--driver-opt="), "image="); ok {
					named = true
					image(name, "docker buildx create")
				}
			}
			if !named {
				bad("%q names no image of the builder, as --driver-opt image=name:tag@sha256:...", command)
			}
		}
		if found := fetch.FindStringSubmatch(command); found != nil && !thisHost[found[2]] && !compared.MatchString(script) {
			bad("%q fetches from %s, and the script compares no checksum and verifies no attestation", command, found[2])
		}
	}
	return problems
}

// unpinnedProgram is for "go install" and "go run" of a package that the
// module does not hold. before are the commands of the script that ran first.
func unpinnedProgram(command string, args []string, env map[string]string, before []string) []string {
	if len(args) == 0 || !exactGoMod.MatchString(args[0]) {
		return []string{fmt.Sprintf("%q: the package is not written out as path@vX.Y.Z", command)}
	}
	path, version, _ := strings.Cut(args[0], "@")
	module, moduleVersion, _ := strings.Cut(env["MODULE"], "@")
	var problems []string
	if module == "" || moduleVersion != version || (path != module && !strings.HasPrefix(path, module+"/")) {
		problems = append(problems, fmt.Sprintf("%q: MODULE of the step is %q, and not the module of that package at %s", command, env["MODULE"], version))
	}
	if !moduleSum.MatchString(env["SUM"]) {
		problems = append(problems, fmt.Sprintf("%q: SUM of the step is %q, and not the checksum of the module, as h1: and 44 characters", command, env["SUM"]))
	}
	checked := false
	for _, earlier := range before {
		checked = checked || earlier == sameModule
	}
	if !checked {
		problems = append(problems, fmt.Sprintf("%q: the script does not compare the module first, with the line %s", command, sameModule))
	}
	return problems
}

// unpinnedUses says which actions of a file are not at a commit with the
// version beside it. An action of the repository itself is no download.
func unpinnedUses(text string) []string {
	var problems []string
	for _, line := range strings.Split(text, "\n") {
		found := usesLine.FindStringSubmatch(line)
		if found == nil {
			continue
		}
		uses := found[1]
		switch {
		case strings.HasPrefix(uses, "./"):
		case strings.HasPrefix(uses, "docker://"):
			if !pinnedImage.MatchString(strings.TrimPrefix(uses, "docker://")) {
				problems = append(problems, fmt.Sprintf("uses %q: the image is not by its tag and its digest", uses))
			}
		case !pinnedAction.MatchString(uses):
			problems = append(problems, fmt.Sprintf("uses %q: not at a commit with its version beside it, as owner/repository@<commit> # v1.2.3", uses))
		}
	}
	return problems
}

type pinStep struct {
	Uses, Run string
	With      map[string]string
	Env       map[string]string
}

type pinJob struct {
	Container yaml.Node
	Services  map[string]struct{ Image string }
	Steps     []pinStep
}

// unpinnedSteps is for the steps of a job or of an action. An action that
// fetches an image takes its name as an input.
func unpinnedSteps(steps []pinStep, local map[string]bool) []string {
	var problems []string
	for _, step := range steps {
		problems = append(problems, unpinned(step.Run, step.Env, local)...)
		switch {
		case strings.HasPrefix(step.Uses, "docker/setup-qemu-action@"):
			if !pinnedImage.MatchString(step.With["image"]) {
				problems = append(problems, fmt.Sprintf("setup-qemu-action: the input image is %q, and not an image by its tag and its digest", step.With["image"]))
			}
		case strings.HasPrefix(step.Uses, "docker/setup-buildx-action@"):
			name := ""
			for _, option := range strings.Fields(step.With["driver-opts"]) {
				if image, ok := strings.CutPrefix(option, "image="); ok {
					name = image
				}
			}
			if !pinnedImage.MatchString(name) {
				problems = append(problems, fmt.Sprintf("setup-buildx-action: driver-opts names the image %q, and not one by its tag and its digest", name))
			}
		}
	}
	return problems
}

// unpinnedWorkflow reads a workflow, or action.yml.
func unpinnedWorkflow(text string) ([]string, error) {
	var file struct {
		Jobs map[string]pinJob
		Runs struct{ Steps []pinStep }
	}
	if err := yaml.Unmarshal([]byte(text), &file); err != nil {
		return nil, err
	}
	problems := unpinnedUses(text)
	local := map[string]bool{}
	scripts := func(steps []pinStep) {
		for _, step := range steps {
			for name := range builtHere(step.Run) {
				local[name] = true
			}
		}
	}
	scripts(file.Runs.Steps)
	for _, job := range file.Jobs {
		scripts(job.Steps)
	}
	problems = append(problems, unpinnedSteps(file.Runs.Steps, local)...)
	for name, job := range file.Jobs {
		var images []string
		switch job.Container.Kind {
		case 0:
		case yaml.ScalarNode:
			images = append(images, job.Container.Value)
		default:
			var container struct{ Image string }
			if err := job.Container.Decode(&container); err != nil {
				return nil, err
			}
			images = append(images, container.Image)
		}
		for _, service := range job.Services {
			images = append(images, service.Image)
		}
		for _, image := range images {
			if !pinnedImage.MatchString(image) {
				problems = append(problems, fmt.Sprintf("the job %s: the image %q is not by its tag and its digest", name, image))
			}
		}
		for _, problem := range unpinnedSteps(job.Steps, local) {
			problems = append(problems, "the job "+name+": "+problem)
		}
	}
	return problems, nil
}

func TestEveryDownloadIsPinned(t *testing.T) {
	read := func(file string) string {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(workflows) < 5 {
		t.Fatalf("%d workflows were found: are they somewhere else now?", len(workflows))
	}
	for _, file := range append(workflows, filepath.Join("..", "action.yml")) {
		problems, err := unpinnedWorkflow(read(file))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, problem := range problems {
			t.Errorf("%s: %s", filepath.Base(file), problem)
		}
	}

	scripts := []string{filepath.Join("..", "Dockerfile")}
	for _, pattern := range []string{"action/*.sh", "release/*.sh", "e2e/*.sh", "spikes/assumptions/*.sh"} {
		found, err := filepath.Glob(filepath.Join("..", filepath.FromSlash(pattern)))
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 0 {
			t.Fatalf("no script is %s: are they somewhere else now?", pattern)
		}
		scripts = append(scripts, found...)
	}
	for _, file := range scripts {
		text := read(file)
		for _, problem := range unpinned(text, nil, builtHere(text)) {
			t.Errorf("%s: %s", file, problem)
		}
	}
}

// The test above passes for a file that it cannot read as well. So: what it
// finds in the files as they are, by name.
func TestThePinsAreRead(t *testing.T) {
	dockerfile, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	bare := regexp.MustCompile(`=[0-9][A-Za-z0-9._]*-r[0-9]+`).ReplaceAllString(string(dockerfile), "")
	if got := unpinned(bare, nil, builtHere(bare)); len(got) != 2 {
		t.Errorf("the Dockerfile without the versions of its packages has %d problems, and two packages are expected:\n%s", len(got), strings.Join(got, "\n"))
	}
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}`)
	for name, want := range map[string]int{"release.yml": 2, "verify.yml": 4} {
		workflow, err := os.ReadFile(filepath.Join("..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := unpinnedWorkflow(digest.ReplaceAllString(string(workflow), ""))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != want {
			t.Errorf("%s without its digests has %d problems, want %d:\n%s", name, len(got), want, strings.Join(got, "\n"))
		}
	}
}

func TestADownloadWithoutAPinFails(t *testing.T) {
	const (
		digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		sum    = "h1:K03sAvbLvDz4hAynpCCUqnNRp+ik9JFSvHbkD/wTPOU="
		tool   = "go install example.com/tool/cmd/it@v1.2.3"
	)
	module := map[string]string{"MODULE": "example.com/tool@v1.2.3", "SUM": sum}
	for name, c := range map[string]struct {
		script string
		env    map[string]string
		want   string // a part of the one problem, or none for a script that passes
	}{
		"packages by version":         {"RUN apk add --no-cache ca-certificates=20261020-r0 git=2.56.1-r0", nil, ""},
		"a package without":           {"RUN apk add --no-cache ca-certificates=20261020-r0 git", nil, `the package "git"`},
		"a package after a backslash": {"RUN apk add --no-cache \\\n  git=2.56.1-r0 \\\n  curl && true", nil, `the package "curl"`},
		"a package by a range":        {"apk add 'git>2'", nil, `the package "git>2"`},
		"another installer":           {"sudo apt-get install -y jq", nil, "installs with apt-get"},
		"pip":                         {"pip install awscli==1.2.3", nil, "installs with pip"},

		"an image by digest":       {"FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine" + digest + " AS build\nFROM build", nil, ""},
		"an image by tag":          {"FROM alpine:3.25", nil, `the image "alpine:3.25"`},
		"an image by digest alone": {"FROM alpine" + digest, nil, "FROM: the image"},
		"an image that is run":     {"docker run -d --name s -p 127.0.0.1:1:1 -e \"A=b:$(openssl rand -base64 32)\" example.com/a/b:1.2" + digest + " serve --port 1", nil, ""},
		"one that is run by tag":   {"test \"$(docker run --rm --entrypoint sh busybox:1.37 -c true)\" = x", nil, `docker run: the image "busybox:1.37"`},
		"one that is pulled":       {"docker pull busybox", nil, `docker pull: the image "busybox"`},
		"one that was built here":  {"docker buildx build --load --tag own:check .\ndocker run --rm own:check version", nil, ""},
		"not the one built here":   {"docker build -t own .\ndocker run --rm other version", nil, `the image "other"`},
		"a builder by digest":      {"docker buildx create --use --driver-opt image=moby/buildkit:v0.35.2" + digest, nil, ""},
		"a builder by tag":         {"docker buildx create --use --driver-opt image=moby/buildkit:v0.35.2", nil, "docker buildx create: the image"},
		"a builder without a name": {"docker buildx create --use", nil, "names no image of the builder"},

		"a program with its checksum": {sameModule + "\n" + tool, module, ""},
		"a program of the repository": {"go run ./e2e/predicted\ngo run -race . -x", nil, ""},
		"a program by version alone":  {tool, nil, ""},
		"the newest program":          {sameModule + "\ngo run example.com/tool/cmd/it@latest ./...", module, "not written out as path@vX.Y.Z"},
		"a program in a variable":     {sameModule + "\ngo install \"$MODULE\"", module, "not written out as path@vX.Y.Z"},
		"another version":             {sameModule + "\n" + tool, map[string]string{"MODULE": "example.com/tool@v1.2.4", "SUM": sum}, "not the module of that package at v1.2.3"},
		"another module":              {sameModule + "\n" + tool, map[string]string{"MODULE": "example.com/too@v1.2.3", "SUM": sum}, "not the module of that package"},
		"no checksum":                 {sameModule + "\n" + tool, map[string]string{"MODULE": "example.com/tool@v1.2.3", "SUM": "h1:"}, "not the checksum of the module"},
		"compared afterwards":         {tool + "\n" + sameModule, module, "does not compare the module first"},

		"a file with its checksum":    {"wget -q -O /tmp/a.zip \"https://example.com/v${V}/a.zip\" \\\n && echo \"${SHA}  /tmp/a.zip\" | sha256sum -c - \\\n && unzip /tmp/a.zip", nil, ""},
		"a file with its attestation": {"curl -fsSL -o \"$a\" https://example.com/a.tar.gz\ngh attestation verify \"$a\" --repo o/r", nil, ""},
		"a file without":              {"curl -fsSL -o a https://example.com/a.tar.gz\ntar -xzf a", nil, "fetches from example.com"},
		"a server of the job":         {"curl -sS --fail -X PUT http://127.0.0.1:9000/bucket\ncurl -sS \"http://$HOST/b\" \"$GITHUB_API_URL/x\"", nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := unpinned(c.script, c.env, builtHere(c.script))
			if name == "a program by version alone" {
				if len(got) != 3 {
					t.Errorf("%d problems, want the module, the checksum, and the comparison:\n%s", len(got), strings.Join(got, "\n"))
				}
				return
			}
			if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
		})
	}
}

func TestAWorkflowWithoutAPinFails(t *testing.T) {
	const (
		commit = "0123456789abcdef0123456789abcdef01234567"
		digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	workflow := func(job string) string {
		return "jobs:\n  one:\n    runs-on: ubuntu-latest\n" + job
	}
	steps := func(lines string) string { return workflow("    steps:\n" + lines) }
	for name, c := range map[string]struct{ text, want string }{
		"actions at a commit": {steps("      - uses: actions/checkout@" + commit + " # v7.0.1\n      - uses: ./\n      - uses: github/codeql-action/init@" + commit + " # v4.39.7\n"), ""},
		"an action at a tag":  {steps("      - uses: actions/checkout@v7\n"), "not at a commit"},
		"no version beside":   {steps("      - id: x\n        uses: actions/checkout@" + commit + "\n"), "not at a commit"},
		"a short commit":      {steps("      - uses: actions/checkout@0123456 # v7.0.1\n"), "not at a commit"},
		"an image as a step":  {steps("      - uses: docker://alpine:3.25\n"), "the image is not by its tag and its digest"},
		"a service by digest": {workflow("    services:\n      s:\n        image: example/s:1.2.3" + digest + "\n"), ""},
		"a service by tag":    {workflow("    services:\n      s:\n        image: example/s:1.2.3\n"), `the job one: the image "example/s:1.2.3"`},
		"a container by tag":  {workflow("    container: node:24\n"), `the image "node:24"`},
		"a container, long":   {workflow("    container:\n      image: node:24\n"), `the image "node:24"`},
		"a script":            {steps("      - run: |\n          sudo apt-get install -y jq\n"), "the job one: \"sudo apt-get install -y jq\" installs with apt-get"},
		"a program":           {steps("      - env:\n          MODULE: example.com/tool@v1.2.3\n          SUM: h1:K03sAvbLvDz4hAynpCCUqnNRp+ik9JFSvHbkD/wTPOU=\n        run: |\n          " + sameModule + "\n          go run example.com/tool/cmd/it@v1.2.3 ./...\n"), ""},
		"an emulator":         {steps("      - uses: docker/setup-qemu-action@" + commit + " # v4.4.0\n        with:\n          image: tonistiigi/binfmt:qemu-v10.2.3-68" + digest + "\n"), ""},
		"the newest emulator": {steps("      - uses: docker/setup-qemu-action@" + commit + " # v4.4.0\n        with:\n          platforms: arm64\n"), "setup-qemu-action: the input image"},
		"a builder":           {steps("      - uses: docker/setup-buildx-action@" + commit + " # v4.1.0\n        with:\n          driver-opts: image=moby/buildkit:v0.35.2" + digest + "\n"), ""},
		"the newest builder":  {steps("      - uses: docker/setup-buildx-action@" + commit + " # v4.1.0\n"), "setup-buildx-action: driver-opts"},
		"a step of an action": {"runs:\n  using: composite\n  steps:\n    - uses: actions/setup-go@v7\n      shell: bash\n", "not at a commit"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := unpinnedWorkflow(c.text)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)) {
				t.Errorf("got %q, want one with %q", got, c.want)
			}
		})
	}
}
