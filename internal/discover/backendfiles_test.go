package discover

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A file of the repository that an argument names belongs to the block, by
// whatever way the engine gets to it from the work tree.
func TestBackendNamesAFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links")
	}
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORK", filepath.Join(top, "work"))
	s3 := func(args string) string { return "terraform {\n  backend \"s3\" {\n" + args + "\n  }\n}\n" }
	n := 0
	// make writes a tree, where a content of "->x" is a link to x.
	make := func(dir string, files map[string]string) string {
		for name, content := range files {
			file := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if len(content) > 2 && content[:2] == "->" {
				err = os.Symlink(content[2:], file)
			} else {
				err = os.WriteFile(file, []byte(content), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	for name, tt := range map[string]struct {
		block, json    string
		recorded       string
		base, head     map[string]string // beside the block
		same           bool
		behind, inFile string
	}{
		"the file is the same":   {block: `shared_config_files = ["aws.conf"]`, base: map[string]string{"root/aws.conf": "a"}, head: map[string]string{"root/aws.conf": "a", "root/other": "b"}, same: true},
		"another content":        {block: `shared_config_files = ["x", "aws.conf"]`, base: map[string]string{"root/aws.conf": "a"}, head: map[string]string{"root/aws.conf": "b"}, inFile: "root/aws.conf"},
		"a file that is new":     {block: `shared_credentials_file = "aws.conf"`, head: map[string]string{"root/aws.conf": "b"}, inFile: "root/aws.conf"},
		"a file that is gone":    {block: `custom_ca_bundle = "ca.pem"`, base: map[string]string{"root/ca.pem": "b"}, inFile: "root/ca.pem"},
		"in a nested argument":   {block: `assume_role_with_web_identity = { web_identity_token_file = "t" }`, base: map[string]string{"root/t": "a"}, head: map[string]string{"root/t": "b"}, inFile: "root/t"},
		"in a nested block":      {block: "exec {\n command = \"./run.sh\"\n}", base: map[string]string{"root/run.sh": "a"}, head: map[string]string{"root/run.sh": "b"}, inFile: "root/run.sh"},
		"in JSON":                {json: `{"terraform":{"backend":{"s3":{"shared_config_files":["aws.conf"]}}}}`, base: map[string]string{"root/aws.conf": "a"}, head: map[string]string{"root/aws.conf": "b"}, inFile: "root/aws.conf"},
		"what init was given":    {recorded: `{"backend":{"type":"s3","config":{"bucket":"b","shared_config_files":["aws.conf"]}}}`, base: map[string]string{"root/aws.conf": "a"}, head: map[string]string{"root/aws.conf": "b"}, inFile: "root/aws.conf"},
		"above the root module":  {block: `shared_config_files = ["../aws.conf"]`, base: map[string]string{"aws.conf": "a"}, head: map[string]string{"aws.conf": "b"}, inFile: "aws.conf"},
		"out and in again":       {block: `shared_config_files = ["../../work/aws.conf"]`, base: map[string]string{"aws.conf": "a"}, head: map[string]string{"aws.conf": "b"}, inFile: "aws.conf"},
		"by its whole path":      {block: `shared_config_files = ["` + top + `/work/aws.conf"]`, base: map[string]string{"aws.conf": "a"}, head: map[string]string{"aws.conf": "b"}, inFile: "aws.conf"},
		"by a variable of a job": {block: `shared_config_files = ["$WORK/aws.conf"]`, base: map[string]string{"aws.conf": "a"}, head: map[string]string{"aws.conf": "b"}, inFile: "aws.conf"},
		"behind a link":          {block: `shared_config_files = ["l"]`, base: map[string]string{"root/l": "->../aws.conf", "aws.conf": "a"}, head: map[string]string{"root/l": "->../aws.conf", "aws.conf": "b"}, inFile: "aws.conf"},
		"a link that is another": {block: `shared_config_files = ["l"]`, base: map[string]string{"root/l": "->/gone/a"}, head: map[string]string{"root/l": "->/gone/b"}, inFile: "root/l"},
		"by a link and by its name": {block: `shared_config_files = ["l"]
 shared_credentials_files = ["aws.conf"]
 custom_ca_bundle = "m"`, base: map[string]string{"root/l": "->aws.conf", "root/m": "->./aws.conf", "root/aws.conf": "a"}, head: map[string]string{"root/l": "->aws.conf", "root/m": "->./aws.conf", "root/aws.conf": "a"}, same: true},
		"another link to the same file": {block: `shared_config_files = ["l"]
 shared_credentials_files = ["aws.conf"]
 custom_ca_bundle = "m"`, base: map[string]string{"root/l": "->aws.conf", "root/m": "->aws.conf", "root/aws.conf": "a"}, head: map[string]string{"root/l": "->../root/aws.conf", "root/m": "->aws.conf", "root/aws.conf": "a"}, inFile: "root/aws.conf"},
		"a link above the file":   {block: `shared_config_files = ["d/../aws.conf"]`, base: map[string]string{"root/d": "->../a/b", "a/b/x": "", "a/aws.conf": "a"}, head: map[string]string{"root/d": "->../a/b", "a/b/x": "", "a/aws.conf": "b"}, inFile: "a/aws.conf"},
		"in a directory":          {block: `config_paths = ["conf"]`, base: map[string]string{"root/conf/x": "a"}, head: map[string]string{"root/conf/x": "b"}, inFile: "root/conf"},
		"a file of the job":       {block: `shared_config_files = ["/gone/aws.conf"]`, base: map[string]string{"gone/aws.conf": "a"}, head: map[string]string{"gone/aws.conf": "b"}, same: true},
		"no name of a file":       {block: `key = "aws.conf"`, base: map[string]string{"root/aws.conf": "a"}, head: map[string]string{"root/aws.conf": "b"}, same: true},
		"credentials as they are": {block: `credentials = "{\"type\": \"x\"}"`, same: true},
	} {
		t.Run(name, func(t *testing.T) {
			n++
			work := filepath.Join(top, "work")
			if err := os.RemoveAll(work); err != nil {
				t.Fatal(err)
			}
			file, text := "root/b.tf", s3(tt.block)
			if tt.json != "" {
				file, text = "root/b.tf.json", tt.json
			}
			// The files of commits are read elsewhere than in the work tree.
			base := make(filepath.Join(top, "checkouts", string(rune('a'+n)), "base"), tt.base)
			head := make(filepath.Join(top, "checkouts", string(rune('a'+n)), "head"), tt.head)
			for _, dir := range []string{base, head, work} {
				make(dir, map[string]string{file: text})
			}
			if tt.recorded != "" {
				make(work, map[string]string{"root/.terraform/terraform.tfstate": tt.recorded})
			}
			in, err := WorkTreeOf(work, "root")
			if err != nil {
				t.Fatal(err)
			}
			a, errA := BackendsIn(base, "root", false, in)
			b, errB := BackendsIn(head, "root", false, in)
			if errA != nil || errB != nil {
				t.Fatal(errA, errB)
			}
			got, _, differ := OtherBackend(a, b)
			if differ == tt.same || got.BehindFile != tt.inFile {
				t.Errorf("differ: %t, behind %q in %q; want %q", differ, got.Behind, got.BehindFile, tt.inFile)
			}
		})
	}
}

func TestWorkTreeOfARecordThatIsNone(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".terraform"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".terraform", "terraform.tfstate"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkTreeOf(dir, "."); err == nil {
		t.Error("what init recorded is not read, and nobody says so")
	}
}
