package worktrunk

import (
	"strings"
	"testing"
)

const block = comment + "\npre-start = \"worldtree up\"\npre-remove = \"worldtree down\"\n"

func TestAddHooksToEmptyOrMissingConfig(t *testing.T) {
	out, added, err := AddHooks("")
	if err != nil || out != block || strings.Join(added, ",") != "pre-start,pre-remove" {
		t.Fatalf("got %q %v %v", out, added, err)
	}
}

func TestAddHooksKeepsThemTopLevel(t *testing.T) {
	in := "# my project\npost-start = \"npm run dev\"\n\n[pre-merge]\ntest = \"npm test\"\n"
	out, _, err := AddHooks(in)
	if err != nil {
		t.Fatal(err)
	}
	want := "# my project\npost-start = \"npm run dev\"\n\n" + block + "\n[pre-merge]\ntest = \"npm test\"\n"
	if out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestAddHooksIgnoresBracketsInMultilineStrings(t *testing.T) {
	in := "post-start = \"\"\"\n[not a table]\n\"\"\"\n[pre-merge]\ntest = \"x\"\n"
	out, _, err := AddHooks(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\"\"\"\n"+block+"\n[pre-merge]") {
		t.Errorf("hooks not placed before the first real table:\n%s", out)
	}
}

func TestAddHooksSkipsCommentsStringsAndArraysWhenFindingTheFirstTable(t *testing.T) {
	for _, head := range []string{
		"# Example: \"\"\"\n",
		"x = \"a # \\\" [b] '''\"  # [c] \"\"\"\n",
		"env = [\n  [1, 2],\n  \"[d]\",\n]\n",
		"y = '''\n[e]\n'''''\n",
	} {
		in := head + "[post-start]\nbuild = \"npm run build\"\n"
		out, _, err := AddHooks(in)
		if want := head + block + "\n[post-start]"; err != nil || !strings.HasPrefix(out, want) {
			t.Errorf("%q: hooks not placed before [post-start]:\n%s", head, out)
		}
	}
}

func TestAddHooksIgnoresHookNamesInsideTablesAndStrings(t *testing.T) {
	for _, in := range []string{
		"[post-start]\npre-start = \"worldtree up\"\npre-remove = \"worldtree down\"\n",
		"post-start = \"\"\"\npre-start = \"worldtree up\"\n\"\"\"\n",
	} {
		out, added, err := AddHooks(in)
		if err != nil || strings.Join(added, ",") != "pre-start,pre-remove" || !strings.Contains(out, block) {
			t.Errorf("%q: got %q %v %v; want both hooks added at top level", in, out, added, err)
		}
	}
}

func TestAddHooksAppendsWithoutTrailingNewlineAndKeepsCRLF(t *testing.T) {
	out, _, _ := AddHooks("post-start = \"x\"")
	if out != "post-start = \"x\"\n"+block {
		t.Errorf("got %q", out)
	}
	out, _, _ = AddHooks("post-start = \"x\"\r\n")
	if !strings.HasSuffix(out, "pre-remove = \"worldtree down\"\r\n") || strings.Count(out, "\r\n") != 4 {
		t.Errorf("CRLF not kept: %q", out)
	}
}

func TestAddHooksIsIdempotentAndAddsOnlyWhatIsMissing(t *testing.T) {
	once, _, _ := AddHooks("")
	twice, added, err := AddHooks(once)
	if err != nil || twice != once || len(added) != 0 {
		t.Fatalf("second run changed the config: %q %v %v", twice, added, err)
	}
	out, added, err := AddHooks("pre-start = 'worldtree up'  # mine\n")
	if err != nil || strings.Join(added, ",") != "pre-remove" || strings.Count(out, "pre-start") != 1 {
		t.Fatalf("got %q %v %v", out, added, err)
	}
}

func TestAddHooksRefusesToMergeIntoAnExistingHook(t *testing.T) {
	for _, in := range []string{
		"pre-start = \"npm ci\"\n",
		"[pre-remove]\ncleanup = \"rm -rf tmp\"\n",
		"[[pre-start]]\ninstall = \"npm ci\"\n",
		"\"pre-start\" = \"npm ci\"\n",
		"'pre-start' = \"npm ci\"\n",
		"\"\\u0070re-start\" = \"npm ci\"\n",
		"pre-start.install = \"npm ci\"\n",
		"pre-start = { install = \"npm ci\" }\n",
		"[post-start]\nx = 1\n[pre-remove.cleanup]\nrun = \"x\"\n",
	} {
		if out, _, err := AddHooks(in); err == nil || !strings.Contains(err.Error(), "yourself") {
			t.Errorf("%q: got %q, %v; want an error", in, out, err)
		}
	}
}
