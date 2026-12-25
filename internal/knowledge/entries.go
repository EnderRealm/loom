package knowledge

import (
	"regexp"
	"strconv"
	"strings"
)

// entryField matches a "key: value" line of a list entry, once its indent and
// dash are off.
var entryField = regexp.MustCompile(`^([A-Za-z_]+):(?:\s+(.*))?$`)

// entry is one mapping of a block list, by key. Text belonging to no key is
// under "".
type entry map[string]string

// note is the entry's note:, or the whole of an entry that is plain text.
func (e entry) note() string {
	if e["note"] != "" {
		return e["note"]
	}
	return e[""]
}

// parseEntries reads the lines of a block list of flat mappings. It works by
// line, as the rest of the loader does, because the store holds values no YAML
// parser accepts (a quoted phrase followed by plain text). A line at the
// column of the entry's first key starts a field; a deeper one continues the
// field above it, folded onto it or, under a `|`, kept as a line of its own.
func parseEntries(lines []string) []entry {
	var out []entry
	var cur entry
	dashCol, keyCol := 0, 0
	key, sep, block := "", " ", false
	finish := func() {
		if cur != nil && !block {
			cur[key] = plainScalar(cur[key])
		}
	}
	start := func(k, v string) {
		finish()
		key, sep, block = k, " ", false
		if v != "" && (v[0] == '|' || v[0] == '>') && strings.Trim(v[1:], "+-0123456789") == "" {
			block = true
			if v[0] == '|' {
				sep = "\n"
			}
			v = ""
		}
		cur[k] = v
	}
	for _, line := range lines {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		col := len(line) - len(strings.TrimLeft(line, " \t"))
		if (text == "-" || strings.HasPrefix(text, "- ")) && (cur == nil || col <= dashCol) {
			finish()
			rest := strings.TrimLeft(text[1:], " ")
			dashCol, keyCol = col, col+len(text)-len(rest)
			cur, key, block = entry{}, "", false
			out = append(out, cur)
			if m := entryField.FindStringSubmatch(rest); m != nil {
				start(m[1], m[2])
			} else {
				start("", rest)
			}
			continue
		}
		if cur == nil {
			continue
		}
		if col <= keyCol {
			if m := entryField.FindStringSubmatch(text); m != nil {
				start(m[1], m[2])
				continue
			}
		}
		if cur[key] == "" {
			cur[key] = text
		} else {
			cur[key] += sep + text
		}
	}
	finish()
	return out
}

// plainScalar takes the quotes off a value that is one quoted scalar, and reads
// a YAML null as no value. Anything else is kept as written.
func plainScalar(v string) string {
	if v == "null" || v == "~" {
		return ""
	}
	if len(v) < 2 || v[0] != v[len(v)-1] {
		return v
	}
	switch v[0] {
	case '"':
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
	case '\'':
		if inner := v[1 : len(v)-1]; !strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
			return strings.ReplaceAll(inner, "''", "'")
		}
	}
	return v
}
