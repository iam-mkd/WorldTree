// Package worktrunk adds WorldTree's hooks to a worktrunk project config (.config/wt.toml):
// `pre-start = "worldtree up"` and `pre-remove = "worldtree down"`. Both are pre-* hooks, which
// worktrunk runs blocking in the worktree (a failure aborts the switch or remove), so an agent
// never starts on a half-started world and a world is down before its worktree is deleted.
package worktrunk

import (
	"fmt"
	"strconv"
	"strings"
)

// ConfigPath is the worktrunk project config, relative to the repository root.
const ConfigPath = ".config/wt.toml"

// Hook is one hook WorldTree needs.
type Hook struct {
	Name    string // worktrunk hook type
	Command string
}

// Hooks are the hooks `worldtree init` adds.
var Hooks = []Hook{
	{"pre-start", "worldtree up"},
	{"pre-remove", "worldtree down"},
}

const comment = "# worldtree: each worktree gets its own isolated world (containers, ports, Postgres, Redis)."

// AddHooks returns config with the missing hooks added as top-level string hooks, placed before
// the first table so they stay top-level. added lists the hooks it added (none: already set up).
// A hook that is already defined with another command, in any form, is not touched: it is an
// error, since merging commands into someone's hook is for them to decide.
func AddHooks(config string) (out string, added []string, err error) {
	sts := statements(config)
	at, top := -1, len(sts) // first table header: its line offset and statement index
	for i, st := range sts {
		if st.table {
			at, top = st.off, i
			break
		}
	}
	var missing []Hook
	for _, h := range Hooks {
		switch {
		case ours(sts[:top], h):
		case defined(sts, top, h.Name):
			return "", nil, fmt.Errorf("%s already defines %s; add %q to it yourself, e.g. as the first step of a pipeline:\n\n[[%s]]\nworldtree = %q\n\n(see https://worktrunk.dev/hook/)", ConfigPath, h.Name, h.Command, h.Name, h.Command)
		default:
			missing = append(missing, h)
		}
	}
	if len(missing) == 0 {
		return config, nil, nil
	}
	nl := "\n"
	if strings.Contains(config, "\r\n") {
		nl = "\r\n"
	}
	block := comment + nl
	for _, h := range missing {
		block += fmt.Sprintf("%s = %q", h.Name, h.Command) + nl
		added = append(added, h.Name)
	}
	switch {
	case at < 0 && config != "" && !strings.HasSuffix(config, "\n"):
		out = config + nl + block
	case at < 0:
		out = config + block
	default:
		out = config[:at] + block + nl + config[at:]
	}
	return out, added, nil
}

// ours reports whether a top-level statement sets h exactly as `worldtree init` writes it.
func ours(top []statement, h Hook) bool {
	for _, st := range top {
		if st.key != h.Name || st.dotted {
			continue
		}
		v := strings.TrimRight(st.value, "\r\n")
		for _, q := range []string{`"`, `'`} {
			if rest, ok := strings.CutPrefix(v, q+h.Command+q); ok {
				rest = strings.TrimSpace(rest)
				return rest == "" || rest[0] == '#'
			}
		}
	}
	return false
}

// defined reports whether the hook is set in any form: a top-level `name = ...` or
// `name.x = ...` (sts[:top]), or a `[name]`, `[name.x]` or `[[name]]` table anywhere.
func defined(sts []statement, top int, name string) bool {
	for i, st := range sts {
		if st.key == name && (st.table || i < top) {
			return true
		}
	}
	return false
}

// statement is a TOML statement: a table header or a key/value pair.
type statement struct {
	off    int    // offset of the line it starts on
	table  bool   // [name...] or [[name...]]
	key    string // first segment of the key or table name, unquoted
	dotted bool   // more segments follow
	value  string // key/value pairs: the raw value through the end of the statement
}

// statements lexes config just enough to find each statement and what it names: comments,
// strings (multi-line ones included) and values spanning lines (arrays) are skipped over.
func statements(s string) []statement {
	var out []statement
	for i := 0; i < len(s); {
		j := skipSpace(s, i)
		if j == len(s) || s[j] == '\r' || s[j] == '\n' || s[j] == '#' {
			i = lineEnd(s, j)
			continue
		}
		st := statement{off: i}
		if s[j] == '[' {
			st.table = true
			if j++; j < len(s) && s[j] == '[' {
				j++
			}
		}
		st.key, st.dotted, j = key(s, j)
		if !st.table {
			if j < len(s) && s[j] == '=' {
				j = skipSpace(s, j+1)
			}
		}
		end := statementEnd(s, j)
		if !st.table {
			st.value = s[j:end]
		}
		out = append(out, st)
		i = end
	}
	return out
}

// key parses a dotted key at i: its first segment (bare, "basic" or 'literal'), whether more
// follow, and the offset after it and any trailing blanks.
func key(s string, i int) (first string, dotted bool, end int) {
	for n := 0; ; n++ {
		i = skipSpace(s, i)
		var seg string
		if i < len(s) && (s[i] == '"' || s[i] == '\'') {
			e := closeString(s, i+1, s[i:i+1])
			seg = strings.TrimSuffix(s[i+1:e], s[i:i+1])
			if s[i] == '"' { // basic: "pre-start" is pre-start
				if u, err := strconv.Unquote(`"` + seg + `"`); err == nil {
					seg = u
				}
			}
			i = e
		} else {
			b := i
			for i < len(s) && (s[i] == '-' || s[i] == '_' || s[i] >= '0' && s[i] <= '9' || s[i]|0x20 >= 'a' && s[i]|0x20 <= 'z') {
				i++
			}
			seg = s[b:i]
		}
		if n == 0 {
			first = seg
		} else {
			dotted = true
		}
		if i = skipSpace(s, i); i >= len(s) || s[i] != '.' {
			return first, dotted, i
		}
		i++
	}
}

// statementEnd returns the offset just past the newline that ends the statement whose rest
// starts at i: the first one outside strings, comments and brackets.
func statementEnd(s string, i int) int {
	depth := 0
	for i < len(s) {
		switch c := s[i]; {
		case c == '\n' && depth <= 0:
			return i + 1
		case c == '#':
			i = lineEnd(s, i) - 1 // the newline, if any, is looked at next
			if s[i] != '\n' {
				return len(s)
			}
			continue
		case strings.HasPrefix(s[i:], `"""`) || strings.HasPrefix(s[i:], `'''`):
			i = closeString(s, i+3, s[i:i+3])
			continue
		case c == '"' || c == '\'':
			i = closeString(s, i+1, s[i:i+1])
			continue
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		}
		i++
	}
	return len(s)
}

// closeString returns the offset just past delimiter d closing the string whose content
// starts at i. A single-line string left open ends at its line's newline.
func closeString(s string, i int, d string) int {
	for i < len(s) {
		switch {
		case d[0] == '"' && s[i] == '\\':
			i += 2
			continue
		case strings.HasPrefix(s[i:], d):
			i += len(d)
			for n := 0; len(d) == 3 && n < 2 && i < len(s) && s[i] == d[0]; n++ {
				i++ // """a"""" : up to two quotes before the closing delimiter belong to the string
			}
			return i
		case len(d) == 1 && s[i] == '\n':
			return i
		}
		i++
	}
	return len(s)
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

// lineEnd returns the offset just past the newline at or after i, or len(s).
func lineEnd(s string, i int) int {
	if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
		return i + n + 1
	}
	return len(s)
}
