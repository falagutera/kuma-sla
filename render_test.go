package main

import (
	"html/template"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBilingualPage(t *testing.T) {
	var cfg domainConfig
	src := "title: SLA · x\nsubtitle: { pt: \"serviços\", en: \"services\" }\ngroups:\n  - name: { pt: Ferramentas, en: Tools }\n    include: [\"a\"]\n  - name: Plain\n    include: [\"b\"]\nfooter:\n  - { text: { en: \"only en\" } }\n"
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Footer[0].Text.PT != "only en" {
		t.Fatalf("fallback: %+v", cfg.Footer[0].Text)
	}
	snap := snapshot{byID: map[int]*Service{}, byName: map[string]*Service{}}
	for i, n := range []string{"a", "b"} {
		snap.Services = append(snap.Services, Service{ID: i + 1, Name: n, SLA: map[string]*float64{}})
	}
	for i := range snap.Services {
		snap.byName[snap.Services[i].Name] = &snap.Services[i]
	}
	v := buildView("sla.example.org", snap, &cfg, "")
	var b strings.Builder
	if err := template.Must(template.New("page").Funcs(tmplFuncs).Parse(pageHTML)).Execute(&b, v); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`<span class="i-pt">Ferramentas</span><span class="i-en">Tools</span>`,
		`<h2>Plain</h2>`,
		`<span class="i-pt">serviços</span><span class="i-en">services</span>`,
		`data-en="SLA · x"`,
		`<span class="i-pt">Serviço</span>`,
		`kuma-sla-lang`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// the fallback page (no config) is bilingual too
	b.Reset()
	template.Must(template.New("page").Funcs(tmplFuncs).Parse(pageHTML)).Execute(&b, buildView("other.host", snap, nil, ""))
	if !strings.Contains(b.String(), "todos os monitores") {
		t.Error("fallback subtitle not translated")
	}
}

// The example config always parses; the local domains/ dir (deployment
// configs, not tracked in git) is checked too when it exists.
func TestDomainConfigsParse(t *testing.T) {
	for _, dir := range []string{"examples/domains", "domains"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.y*ml"))
		if len(files) == 0 {
			if dir == "examples/domains" {
				t.Fatal("no example config")
			}
			continue
		}
		cfgs := (&server{cfgDir: dir}).loadConfigs()
		if len(cfgs) != len(files) {
			t.Fatalf("%s: %d of %d configs parsed", dir, len(cfgs), len(files))
		}
		for host, c := range cfgs {
			for _, g := range c.Groups {
				if g.Name.PT == "" || g.Name.EN == "" {
					t.Errorf("%s: group without name", host)
				}
			}
		}
	}
}

func fp(v float64) *float64 { return &v }

// The page opens on the first window (7 days); ?w= picks another, anything
// else falls back to the first. The numbers at the top follow the window.
func TestWindowTabs(t *testing.T) {
	snap := snapshot{byID: map[int]*Service{}, byName: map[string]*Service{}}
	snap.Services = []Service{
		{ID: 1, Name: "a", SLA: map[string]*float64{"7d": fp(100), "90d": fp(98.5)}},
		{ID: 2, Name: "b", SLA: map[string]*float64{"7d": fp(99.5), "90d": fp(99.95)}},
		{ID: 3, Name: "c", SLA: map[string]*float64{}},
	}
	tmpl := template.Must(template.New("page").Funcs(tmplFuncs).Parse(pageHTML))
	cases := []struct {
		w, want         string
		days, high, low int
		avg             float64
	}{
		{"", "7d", 7, 1, 0, 99.75},
		{"90d", "90d", 90, 1, 1, 99.225},
		{"6m", "7d", 7, 1, 0, 99.75},
		{"<x>", "7d", 7, 1, 0, 99.75},
	}
	for _, c := range cases {
		v := buildView("sla.example.org", snap, nil, c.w)
		if v.Window != c.want || v.Days != c.days {
			t.Errorf("w=%q: window %s/%d, want %s/%d", c.w, v.Window, v.Days, c.want, c.days)
		}
		if v.Count != 3 || v.Measured != 2 || v.High != c.high || v.Low != c.low || v.Avg == nil || *v.Avg != c.avg {
			t.Errorf("w=%q: count=%d measured=%d high=%d low=%d avg=%v", c.w, v.Count, v.Measured, v.High, v.Low, v.Avg)
		}
		var b strings.Builder
		if err := tmpl.Execute(&b, v); err != nil {
			t.Fatal(err)
		}
		page := b.String()
		cur := `href="?w=` + c.want + `" aria-current="page"`
		if c.want == windows[0].Key {
			cur = `href="/" aria-current="page"`
		}
		if !strings.Contains(page, cur) || strings.Count(page, `aria-current="page"`) != 1 {
			t.Errorf("w=%q: the %s tab is not the only current one", c.w, c.want)
		}
		if strings.Contains(page, "&lt;x&gt;") || strings.Contains(page, "<x>") {
			t.Errorf("w=%q: the query value reached the page", c.w)
		}
	}
}

// The theme and the "part of" link come only from the domain's YAML: no
// hostname is special. Without `theme:` (or with an unknown one) it is bolha.
func TestThemeAndPartOf(t *testing.T) {
	tmpl := template.Must(template.New("page").Funcs(tmplFuncs).Parse(pageHTML))
	render := func(v view) string {
		var b strings.Builder
		if err := tmpl.Execute(&b, v); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for _, host := range []string{"sla.gutocarvalho.net", "sla.bolha.io", "example.org"} {
		v := buildView(host, snapshot{}, nil, "")
		if v.Theme != "bolha" || v.PartOf != nil {
			t.Errorf("%s without config: theme %s, part_of %v", host, v.Theme, v.PartOf)
		}
		if p := render(v); strings.Contains(p, "parte d") || strings.Contains(p, "part of") {
			t.Errorf("%s without config: footer has a 'part of'", host)
		}
	}
	var cfg domainConfig
	src := "theme: GCN\npart_of: { text: { pt: \"parte do exemplo\", en: \"part of example\" }, url: \"https://example.org\" }\n"
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	v := buildView("sla.example.org", snapshot{}, &cfg, "")
	p := render(v)
	if v.Theme != "gcn" || !strings.Contains(p, `data-family="gcn"`) {
		t.Errorf("config theme ignored: %s", v.Theme)
	}
	if !strings.Contains(p, `<a href="https://example.org"><span class="i-pt">parte do exemplo</span><span class="i-en">part of example</span></a>`) {
		t.Error("part_of link missing from the footer")
	}
	if strings.Contains(p, `data-switch="off"`) || !strings.Contains(p, `class="fam"`) {
		t.Error("theme switch hidden by default")
	}
	off := false
	p = render(buildView("x", snapshot{}, &domainConfig{Switch: &off}, ""))
	if !strings.Contains(p, `data-switch="off"`) || strings.Contains(p, `class="fam"`) {
		t.Error("theme_switch: false did not hide the switch")
	}
	if got := buildView("x", snapshot{}, &domainConfig{Theme: "blue"}, "").Theme; got != "bolha" {
		t.Errorf("unknown config theme: %s, want bolha", got)
	}
}

// The bar runs from 99% (empty) to 100% (full) in steps of 5, as a class.
func TestBarClass(t *testing.T) {
	for v, want := range map[float64]string{100: "w100", 99.999: "w95", 99.98: "w95", 99.95: "w95", 99.5: "w50", 99.54: "w50", 99.02: "w0", 99: "w0", 42: "w0"} {
		if got := barClass(fp(v)); got != want {
			t.Errorf("barClass(%v) = %s, want %s", v, got, want)
		}
	}
	if barClass(nil) != "w0" {
		t.Error("barClass(nil)")
	}
}
