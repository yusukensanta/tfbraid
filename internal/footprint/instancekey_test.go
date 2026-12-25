package footprint

import "testing"

// Keys are written as HCL quotes them, which is how the engines write the
// address of an instance: the two characters that begin a template doubled at
// their first, and what cannot be printed as \uXXXX. That the engines do
// write them so is shown with an engine, in internal/tx.
func TestInstanceKey(t *testing.T) {
	for key, want := range map[string]string{
		"":            `""`,
		"plain":       `"plain"`,
		"a${b}":       `"a$${b}"`,
		"c%{d}":       `"c%%{d}"`,
		"${":          `"$${"`,
		"%{":          `"%%{"`,
		"$":           `"$"`,
		"x$":          `"x$"`,
		"$ {apart}":   `"$ {apart}"`,
		"$${twice}":   `"$$${twice}"`,
		"100%":        `"100%"`,
		`q"uote`:      `"q\"uote"`,
		`back\slash`:  `"back\\slash"`,
		"tab\tkey":    `"tab\tkey"`,
		"line\nbreak": `"line\nbreak"`,
		"cr\rhere":    `"cr\rhere"`,
		"ünï 日本":      `"ünï 日本"`,
		"bell\a":      `"bell\u0007"`,
		"nul\x00":     `"nul\u0000"`,
		"\U000e0001":  `"\U000e0001"`,
		"dot.and[b]":  `"dot.and[b]"`,
	} {
		if got := InstanceKey(key); got != want {
			t.Errorf("InstanceKey(%q) = %s, want %s", key, got, want)
		}
	}
}
