package engine

import (
	"slices"
	"testing"
)

func TestVarFiles(t *testing.T) {
	each := func(options string) []string {
		return []string{"TF_CLI_ARGS_plan=" + options, "TF_CLI_ARGS_apply=" + options, "TF_CLI_ARGS_import=" + options}
	}
	for _, tt := range []struct {
		env  []string
		want []string
		all  bool
	}{
		{[]string{"HOME=/root", "MY_TF_CLI_ARGS=-var-file=x", "TF_CLI_ARGS_plan=-no-color"}, nil, true},
		{each("-no-color -var-file=envs/a.tfvars --var-file b.tfvars"), []string{"envs/a.tfvars", "b.tfvars"}, true},
		{each("-var-file=g -var-file=s -var-file=g"), []string{"s", "g"}, true},
		{append(each("-var-file=a"), "TF_CLI_ARGS_destroy=-var-file=b", "TF_CLI_ARGS_console=-var-file=b"), []string{"a"}, true},
		{each("-var-file=a")[:1], []string{"a"}, false},
		{[]string{"TF_CLI_ARGS_plan=-var-file=a", "TF_CLI_ARGS_import=-var-file=a"}, []string{"a"}, false},
		{each("-var-file=a")[:2], []string{"a"}, false},
		{each("-var-file=a")[1:], nil, false},
		{append(each("-var-file=a")[:2], "TF_CLI_ARGS_import=-var-file=b"), []string{"a"}, false},
		{append(each("-var-file=a -var-file=b")[:2], "TF_CLI_ARGS_import=-var-file=b -var-file=a"), []string{"a", "b"}, false},
		{each("-var r=us -var-file=a"), []string{"a"}, false},
		{each("-var=r=us"), nil, false},
		{each("-var 'r=us'"), nil, false},
		{each("-var-file='a b'"), nil, false},
		{each(`-var-file=a\ b`), nil, false},
		{each("-var-file"), nil, false},
		{[]string{"TF_CLI_ARGS=-var-file=a"}, nil, false},
	} {
		if got, all := VarFiles(tt.env); !slices.Equal(got, tt.want) || all != tt.all {
			t.Errorf("%q: %q, %t; want %q, %t", tt.env, got, all, tt.want, tt.all)
		}
	}
}
