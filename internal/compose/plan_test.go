package compose

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestVersionAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"2.24.0": true, "v2.24.0": true, "2.29.1-desktop.1": true, "5.7.1": true,
		"2.23.3": false, "1.29.2": false, "2.24-rc1": true,
	} {
		got, err := versionAtLeast(v, 2, 24)
		if err != nil || got != want {
			t.Errorf("versionAtLeast(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	if _, err := versionAtLeast("garbage", 2, 24); err == nil {
		t.Error("want error for unparseable version")
	}
}

func TestWithin(t *testing.T) {
	cases := []struct {
		p, dir string
		want   bool
	}{
		{"/w/app/data", "/w/app", true},
		{"/w/app", "/w/app", false},
		{"/w/application", "/w/app", false}, // prefix of the name, not the path
		{"/w/app/../other", "/w/app", false},
		{"/dev/shm", "/dev", true},
	}
	for _, c := range cases {
		if got := within(c.p, c.dir); got != c.want {
			t.Errorf("within(%q, %q) = %v, want %v", c.p, c.dir, got, c.want)
		}
	}
}

func TestNewPlanRequiresIdentity(t *testing.T) {
	if _, err := NewPlan(&Config{Name: "x"}, Options{Project: "p", ProjectDir: "/w"}); err == nil {
		t.Error("want error without WorldID")
	}
}

func TestRenderRefusesMissingLease(t *testing.T) {
	cfg := &Config{Name: "x", Services: map[string]Service{
		"db": {Ports: []Port{{Target: 5432, Published: "5432", Protocol: "tcp"}}},
	}}
	p, err := NewPlan(cfg, Options{WorldID: "id", Project: "wt-x-id", ProjectDir: "/w/x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Render(map[string]int{}); err == nil || !strings.Contains(err.Error(), "db//5432/tcp") {
		t.Errorf("want missing-lease error naming the key, got %v", err)
	}
}

func TestDuplicatePortKeysAreDistinct(t *testing.T) {
	cfg := &Config{Name: "x", Services: map[string]Service{
		"web": {Ports: []Port{
			{Target: 80, Published: "80", Protocol: "tcp"},
			{Target: 80, Published: "8080", Protocol: "tcp"},
		}},
	}}
	p, err := NewPlan(cfg, Options{WorldID: "id", Project: "wt-x-id", ProjectDir: "/w/x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Ports) != 2 || p.Ports[0].Key == p.Ports[1].Key {
		t.Fatalf("want 2 distinct keys, got %+v", p.Ports)
	}
	if p.Ports[1].Key != "web//80/tcp#2" {
		t.Errorf("second key = %q", p.Ports[1].Key)
	}
}

func TestBindInsideProjectIsUntouched(t *testing.T) {
	cfg := &Config{Name: "x", Services: map[string]Service{
		"db": {Volumes: []Mount{{Type: "bind", Source: "/w/x/pgdata", Target: "/var/lib/postgresql/data"}}},
	}}
	p, err := NewPlan(cfg, Options{WorldID: "id", Project: "wt-x-id", ProjectDir: "/w/x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.services["db"].binds) != 0 || len(p.Findings) != 0 {
		t.Errorf("bind inside project should be left alone: %+v %+v", p.services["db"], p.Findings)
	}
}

func TestSharedMountsAreThoseReportedShared(t *testing.T) {
	cfg := &Config{Name: "x",
		Services: map[string]Service{"app": {Volumes: []Mount{
			{Type: "volume", Source: "cache", Target: "/cache"},
			{Type: "volume", Source: "data", Target: "/data"},
			{Type: "bind", Source: "/etc/localtime", Target: "/etc/localtime"},
			{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"},
			{Type: "bind", Source: "/srv/certs", Target: "/certs", ReadOnly: true},
			{Type: "bind", Source: "/srv/app.conf", Target: "/app.conf"},
			{Type: "bind", Source: "/srv/uploads", Target: "/uploads"},
			{Type: "bind", Source: "/w/x/src", Target: "/src"},
		}}},
		Volumes: map[string]Volume{"cache": {Name: "shared-cache", External: true}, "data": {}},
	}
	p, err := NewPlan(cfg, Options{WorldID: "id", Project: "wt-x-id", ProjectDir: "/w/x",
		IsFile: func(p string) bool { return p == "/srv/app.conf" }})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range p.Shared {
		if m.Service != "app" {
			t.Errorf("shared mount of service %q", m.Service)
		}
		got[m.Target] = m.Code
		if wantType := map[bool]string{true: "volume", false: "bind"}[m.Code == "external-volume"]; m.Type != wantType {
			t.Errorf("%s: type %q, want %q", m.Target, m.Type, wantType)
		}
		if (m.Code == "external-volume") != (m.Volume == "shared-cache") || (m.Code == "shared-readonly-bind") != m.ReadOnly {
			t.Errorf("%s: volume %q read-only %v", m.Target, m.Volume, m.ReadOnly)
		}
	}
	want := map[string]string{
		"/cache": "external-volume", "/etc/localtime": "system-bind", "/var/run/docker.sock": "docker-socket",
		"/certs": "shared-readonly-bind", "/app.conf": "shared-file-bind",
	}
	if len(got) != len(want) {
		t.Errorf("shared = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("shared[%s] = %q, want %q", k, got[k], v)
		}
	}
}

// Every error and warning tells the user what to do, and README documents it.
func TestEveryErrorAndWarningHasAFixAndIsDocumented(t *testing.T) {
	src, err := os.ReadFile("plan.go")
	if err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	codes := regexp.MustCompile(`p\.add\((Warn|Error), [^,]+, "([a-z-]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(codes) < 10 {
		t.Fatalf("found only %d error/warning codes in plan.go; is the pattern stale?", len(codes))
	}
	for _, m := range codes {
		if fixes[m[2]] == "" {
			t.Errorf("%s %q has no entry in fixes", m[1], m[2])
		}
		if !strings.Contains(string(readme), "`"+m[2]+"`") {
			t.Errorf("README.md does not document %q", m[2])
		}
	}
}
