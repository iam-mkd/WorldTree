// Package worktrunk adds WorldTree's hooks to a worktrunk project config (.config/wt.toml):
// `pre-start = "worldtree up"` and `pre-remove = "worldtree down"`. Both are pre-* hooks, which
// worktrunk runs blocking in the worktree (a failure aborts the switch or remove), so an agent
// never starts on a half-started world and a world is down before its worktree is deleted.
package worktrunk

import (
	"fmt"
	"regexp"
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
	var missing []Hook
	for _, h := range Hooks {
		switch {
		case ours(config, h):
		case defined(config, h.Name):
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
	at := firstTable(config)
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

// ours reports whether h is already set exactly as `worldtree init` writes it.
func ours(config string, h Hook) bool {
	re := regexp.MustCompile(`(?m)^[ \t]*"?` + regexp.QuoteMeta(h.Name) + `"?[ \t]*=[ \t]*["']` + regexp.QuoteMeta(h.Command) + `["'][ \t]*(#.*)?\r?$`)
	return re.MatchString(config)
}

// defined reports whether the hook is set in any form: `name = ...`, `[name]` or `[[name]]`.
func defined(config, name string) bool {
	q := `"?` + regexp.QuoteMeta(name) + `"?`
	re := regexp.MustCompile(`(?m)^[ \t]*(` + q + `[ \t]*=|\[\[?[ \t]*` + q + `[ \t]*\]\]?)`)
	return re.MatchString(config)
}

// firstTable returns the offset of the first line that opens a table (`[x]` or `[[x]]`)
// outside a multi-line string, or -1.
func firstTable(config string) int {
	inML := ""
	off := 0
	for _, line := range strings.SplitAfter(config, "\n") {
		t := strings.TrimSpace(line)
		if inML == "" && strings.HasPrefix(t, "[") {
			return off
		}
		for _, d := range []string{`"""`, `'''`} {
			if (inML == "" || inML == d) && strings.Count(line, d)%2 == 1 {
				if inML == "" {
					inML = d
				} else {
					inML = ""
				}
			}
		}
		off += len(line)
	}
	return -1
}
