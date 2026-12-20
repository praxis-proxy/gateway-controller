package praxis

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

// praxis refuses a config when its alias scan reads a yaml alias in the raw
// text: a `*` at a node boundary followed by an anchor-name character,
// outside what the scan tracks as a quoted scalar or a comment (praxis
// v0.8.0, crates/core/src/config/parse.rs, reject_yaml_aliases). the scan
// reads text, not yaml: it refuses the plain scalar `foo *bar`, and it reads
// each line from every quote state an earlier line may have left open, so a
// stray quote in one scalar exposes a `*` inside another that is quoted.

const (
	// starEscape spells `*` in a double-quoted scalar without the byte the scan looks for.
	starEscape = `\x2A`
	// yamlLineBreaks are the characters the scan ends a line at.
	yamlLineBreaks = "\n\r\u0085\u2028\u2029"
)

// aliasScanSafe returns rendered when the scan accepts it, else cfg rendered again with each alias-like string double-quoted and its `*` escaped.
func aliasScanSafe(rendered []byte, cfg any) ([]byte, error) {
	if !aliasScanRejects(string(rendered)) {
		return rendered, nil
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}

	// the emitter cannot be told how to style one scalar, but it must
	// double-quote a scalar that holds a control character and write
	// that character as an escape: a stand-in for `*` gets both, and
	// its escape is then rewritten to the one for `*`
	var held []string
	mapStrings(tree, func(s string) string {
		held = append(held, s)
		return s
	})
	stand, standEscape, ok := unusedControlCharacter(held)
	if !ok {
		return nil, errors.New("no control character is free to stand in for '*'")
	}
	tree = mapStrings(tree, func(s string) string {
		if !aliasLike(s) {
			return s
		}
		return strings.ReplaceAll(s, "*", stand)
	})
	if raw, err = json.Marshal(tree); err != nil {
		return nil, err
	}
	safe, err := yaml.JSONToYAML(raw)
	if err != nil {
		return nil, err
	}
	safe = bytes.ReplaceAll(safe, []byte(standEscape), []byte(starEscape))

	// none of this is taken on trust: the result must pass the scan and read back as the same document
	if aliasScanRejects(string(safe)) {
		return nil, errors.New("the Praxis alias scan refuses the escaped configuration")
	}
	want, err := yaml.YAMLToJSON(rendered)
	if err != nil {
		return nil, err
	}
	got, err := yaml.YAMLToJSON(safe)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(got, want) {
		return nil, errors.New("the escaped configuration reads back differently")
	}
	return safe, nil
}

// mapStrings returns value with every string in it, map keys included, replaced by what replace returns for it.
func mapStrings(value any, replace func(string) string) any {
	switch typed := value.(type) {
	case map[string]any:
		mapped := make(map[string]any, len(typed))
		for key, item := range typed {
			mapped[replace(key)] = mapStrings(item, replace)
		}
		return mapped
	case []any:
		mapped := make([]any, 0, len(typed))
		for _, item := range typed {
			mapped = append(mapped, mapStrings(item, replace))
		}
		return mapped
	case string:
		return replace(typed)
	default:
		return value
	}
}

// unusedControlCharacter picks a control character that no held string contains, raw or as the emitter's escape for it.
func unusedControlCharacter(held []string) (character, escape string, ok bool) {
	// only those the emitter writes as \xNN; the others have escapes of their own
	for _, candidate := range "\x01\x02\x03\x04\x05\x06\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1c\x1d\x1e\x1f" {
		character, escape = string(candidate), fmt.Sprintf(`\x%02X`, candidate)
		if !anyContains(held, character, escape) {
			return character, escape, true
		}
	}
	return "", "", false
}

func anyContains(held []string, substrings ...string) bool {
	for _, s := range held {
		for _, substring := range substrings {
			if strings.Contains(s, substring) {
				return true
			}
		}
	}
	return false
}

var (
	// aliasInside matches a run of `*` and an anchor-name character after a node boundary or a line break.
	aliasInside = regexp.MustCompile(`[ \t\[{,:?\-\n\r\x{85}\x{2028}\x{2029}]\*+[0-9A-Za-z_-]`)
	// aliasAtStart matches the same at the start of a string, where only a multi-line rendering leaves it bare.
	aliasAtStart = regexp.MustCompile(`^\*+[0-9A-Za-z_-]`)
)

// aliasLike reports whether s holds what the scan could take for an alias, however s is rendered.
func aliasLike(s string) bool {
	return aliasInside.MatchString(s) || aliasAtStart.MatchString(s) && strings.ContainsAny(s, yamlLineBreaks)
}

func anchorNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func nodeBoundaryByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '[' || c == '{' || c == ',' || c == ':' || c == '-' || c == '?'
}

// aliasScanRejects reports whether the scan refuses text; it ports reject_yaml_aliases and keeps its shape.
func aliasScanRejects(text string) bool {
	var open []byte // the quotes some reading of the previous line left open
	for line := range strings.FieldsFuncSeq(text, func(r rune) bool { return strings.ContainsRune(yamlLineBreaks, r) }) {
		var stillOpen []byte
		for reading := -1; reading < len(open); reading++ {
			var start byte
			if reading >= 0 {
				start = open[reading]
			}
			alias, quote := scanAliasLine(line, start)
			if alias {
				return true
			}
			if quote != 0 && !bytes.Contains(stillOpen, []byte{quote}) {
				stillOpen = append(stillOpen, quote)
			}
		}
		open = stillOpen
	}
	return false
}

// scanAliasLine ports scan_line: it reads a line from inside the quote start, or outside any when start is zero, and returns the quote left open.
func scanAliasLine(line string, start byte) (alias bool, open byte) {
	atBoundary, previousBlank := start == 0, true
	quote := start
	previousStar, escaped := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if previousStar && anchorNameByte(c) {
			return true, 0
		}
		previousStar = false
		if quote != 0 {
			closes := c == quote && !escaped
			escaped = quote == '"' && c == '\\' && !escaped
			if closes {
				quote = 0
			}
			atBoundary = false
		} else {
			switch {
			case c == '#' && previousBlank:
				return false, 0
			case (c == '\'' || c == '"') && atBoundary:
				quote, atBoundary = c, false
			case c == '*' && atBoundary:
				previousStar = true
			default:
				atBoundary = nodeBoundaryByte(c)
			}
		}
		previousBlank = c == ' ' || c == '\t'
	}
	return false, quote
}
