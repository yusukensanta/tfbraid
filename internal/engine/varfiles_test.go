package engine

import (
	"slices"
	"testing"
)

func TestVarFiles(t *testing.T) {
	for _, tt := range []struct {
		env  []string
		want []string
		all  bool
	}{
		{[]string{"HOME=/root", "MY_TF_CLI_ARGS=-var-file=x"}, nil, true},
		{[]string{"TF_CLI_ARGS=-no-color -var-file=envs/a.tfvars --var-file b.tfvars"}, []string{"envs/a.tfvars", "b.tfvars"}, true},
		{[]string{"TF_CLI_ARGS_plan=-var-file=a", "TF_CLI_ARGS_import=-var-file=a", "TF_CLI_ARGS_apply=-var-file=a", "TF_CLI_ARGS=-var-file=c"}, []string{"a", "c"}, true},
		{[]string{"TF_CLI_ARGS_plan=-var-file=a"}, []string{"a"}, false},
		{[]string{"TF_CLI_ARGS_plan=-var-file=a", "TF_CLI_ARGS_apply=-var-file=b"}, []string{"a", "b"}, false},
		{[]string{"TF_CLI_ARGS_plan=-var 'r=us'"}, nil, true},
		{[]string{"TF_CLI_ARGS_plan=-var-file='a b'"}, nil, false},
		{[]string{`TF_CLI_ARGS_plan=-var-file=a\ b`}, nil, false},
		{[]string{"TF_CLI_ARGS_plan=-var-file"}, nil, false},
	} {
		if got, all := VarFiles(tt.env); !slices.Equal(got, tt.want) || all != tt.all {
			t.Errorf("%q: %q, %t; want %q, %t", tt.env, got, all, tt.want, tt.all)
		}
	}
}
