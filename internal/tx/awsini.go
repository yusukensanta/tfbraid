package tx

import "strings"

// This file reads a file with settings of AWS as the SDK does that tfbraid is
// built with, and that reads the settings for a coordinator in S3:
// aws-sdk-go-v2/config v1.34.5, its package internal/ini (tokenize.go,
// parse.go, strings.go). That package cannot be used from here, so this is
// the same reading written again, and a test compares the two through
// config.LoadSharedConfigProfile on a table of files
// (TestSettingsAreReadAsTheSDKReadsThem). Whoever moves the version of the
// SDK in go.mod reads these files of it again, and the test fails where the
// two differ on a case of its table, or on a file that another test makes at
// random (CONTRIBUTING.md, "Pinned versions").
//
// What differs from a reading line by line: a pair of quotes around a value
// is not part of it; a comment begins at the first " #", " ;", or the same
// after a tab, wherever it is; and a line that begins with a blank goes on
// with the value of the line before it, behind a line break, or is a setting
// of its own if it has a "=" or a ":".

// sdkOfSettings is the version of github.com/aws/aws-sdk-go-v2/config whose
// internal/ini this file was read against. A test compares it with go.mod.
const sdkOfSettings = "v1.34.5"

// awsSetting is one value of a file with settings of AWS, as the SDK has it.
type awsSetting struct{ section, key, value string }

// settingsAsTheSDK returns the settings of a file, each key in small letters,
// in the order in which they first come. A key that a section has twice has
// its last value, and sections of one name are one.
func settingsAsTheSDK(contents string) []awsSetting {
	var out []awsSetting
	at := map[[2]string]int{} // where a key of a section is in out
	section, key := "", ""
	set := func(k, v string) {
		if section == "" {
			return // before the first section, which the SDK passes over
		}
		key = k
		id := [2]string{section, k}
		if i, has := at[id]; has {
			out[i].value = v
		} else {
			at[id] = len(out)
			out = append(out, awsSetting{section, k, v})
		}
	}
	for _, line := range strings.Split(contents, "\n") {
		if left := strings.TrimLeft(line, " \t"); strings.TrimSpace(line) == "" || strings.HasPrefix(left, "#") || strings.HasPrefix(left, ";") {
			continue
		}
		// A section: "[name]" or "[type name]", with a comment behind it.
		head, _, _ := strings.Cut(line, "#")
		head, _, _ = strings.Cut(head, ";")
		if head = strings.TrimSpace(head); len(head) >= 2 && strings.HasPrefix(head, "[") && strings.HasSuffix(head, "]") {
			section, key = nameOfSection(strings.TrimSpace(head[1:len(head)-1])), ""
			continue
		}
		indented := line[0] == ' ' || line[0] == '\t'
		if !indented {
			if k, v, ok := splitSetting(strings.TrimRight(withoutComment(line), " \t")); ok {
				set(strings.ToLower(k), unquoted(v))
			}
			continue
		}
		left := strings.TrimLeft(line, " \t")
		id := [2]string{section, key}
		i, has := at[id]
		if k, v, ok := splitSetting(left); ok {
			if section == "" {
				continue
			}
			// Under a setting without a value it is a setting of that one,
			// which is no value of it. Else it is a setting of its own.
			if key == "" || has && out[i].value != "" {
				set(strings.ToLower(k), strings.TrimSpace(withoutComment(unquoted(v))))
			}
			continue
		}
		// The value of the setting before it goes on, with the comment.
		if key != "" && has && out[i].value != "" {
			out[i].value += "\n" + left
		}
	}
	return out
}

// withoutComment cuts a line at the comment behind a setting.
func withoutComment(s string) string {
	for _, begin := range []string{" #", " ;", "\t#", "\t;"} {
		s, _, _ = strings.Cut(s, begin)
	}
	return s
}

// splitSetting splits a line at the first "=" or ":" of it.
func splitSetting(s string) (key, value string, ok bool) {
	equals, colon := strings.Index(s, "="), strings.Index(s, ":")
	sep := "="
	if equals == -1 || colon != -1 && colon < equals {
		sep = ":"
	}
	if key, value, ok = strings.Cut(s, sep); !ok {
		return "", "", false
	}
	return strings.TrimSpace(key), strings.TrimSpace(value), true
}

// unquoted takes one pair of quotes from around a value.
func unquoted(s string) string {
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return s[1 : len(s)-1]
	}
	return s
}

// nameOfSection returns the name by which the SDK keeps a section: its type
// and its name with one blank between them, or the name alone.
func nameOfSection(s string) string {
	first := 0
	for i, r := range s {
		if r == ' ' || r == '\t' {
			if first == 0 {
				first = i
			}
		} else if first != 0 {
			return s[:first] + " " + s[i:]
		}
	}
	if first == 0 {
		return s
	}
	return ""
}
