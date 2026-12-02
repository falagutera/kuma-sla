// kuma-sla — a per-service SLA dashboard built from Uptime Kuma's database.
//
// It reads kuma.db (SQLite) read-only and computes uptime per window
// (today / 7d / 30d / 90d / 180d / 365d) for each active monitor:
//   - long windows: the aggregated stat_daily table (up/down per day)
//   - "today": the heartbeat table (freshest, intraday)
//
// WHAT each hostname shows is defined by one YAML per domain (CONFIG_DIR):
// a file <hostname>.yaml with groups and monitor selectors (exact name,
// id:N or glob:pattern). Requests are routed by Host. When no config
// matches, it falls back to listing every active monitor.
//
// Static binary: the only external dependencies are the pure-Go SQLite
// driver and a YAML parser.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"

	"kuma-sla/internal/relnotes"
)

// Windows, in tab order; the first one is what the page opens on. "today" is
// handled separately (heartbeat).
var windows = []struct {
	Key  string
	Days int
}{
	{"7d", 7},
	{"30d", 30},
	{"90d", 90},
	{"180d", 180},
	{"365d", 365},
}

// assetFS holds the synced look (assets/style.css and fonts, from open/gcn/ui)
// and kuma-sla's own rules (assets/kuma-sla.css), served under /assets/.
//
//go:embed assets
var assetFS embed.FS

// Themes: bolha (yellow accent) and gcn (red accent), as in open/gcn/ui.
const (
	themeBolha = "bolha"
	themeGCN   = "gcn"
)

// coverageSlackDays is how many days short of a window a monitor's history may
// be and still have that window reported.
const coverageSlackDays = 2

// Service is the computed SLA of a monitor.
type Service struct {
	ID     int
	Name   string
	Target string              // host from url, or hostname[:port] (for label_by: host)
	Today  *float64            // nil = no data
	SLA    map[string]*float64 // window key -> % (nil = no data)
}

type snapshot struct {
	Generated time.Time
	Services  []Service // sorted by name
	byID      map[int]*Service
	byName    map[string]*Service // key = lowercased name
	Failed    bool                // the last refresh failed (the error is logged, never shown)
}

// ---- per-domain config (YAML) ----

type domainConfig struct {
	Title    text    `yaml:"title"`
	Subtitle text    `yaml:"subtitle"`
	LabelBy  string  `yaml:"label_by"`     // "name" (default) or "host" (url host / hostname[:port])
	Theme    string  `yaml:"theme"`        // "bolha" (default) or "gcn"
	PartOf   *link   `yaml:"part_of"`      // optional "part of …" link at the start of the footer
	Switch   *bool   `yaml:"theme_switch"` // show the bolha/gcn switch (default true)
	Include  []incl  `yaml:"include"`      // implicit single group (no heading)
	Groups   []group `yaml:"groups"`
	Footer   []link  `yaml:"footer"` // footer items; empty = default footer
}

// link is a footer item: a text and an optional URL.
type link struct {
	Text text   `yaml:"text"`
	URL  string `yaml:"url"`
}

// text is a bilingual string. In YAML it is either a plain string (same in
// both languages) or a map {pt: ..., en: ...}; a missing side falls back to
// the other one.
type text struct {
	PT, EN string
}

func (t *text) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		t.PT = strings.TrimSpace(node.Value)
		t.EN = t.PT
		return nil
	}
	var m struct {
		PT string `yaml:"pt"`
		EN string `yaml:"en"`
	}
	if err := node.Decode(&m); err != nil {
		return err
	}
	t.PT, t.EN = strings.TrimSpace(m.PT), strings.TrimSpace(m.EN)
	if t.PT == "" {
		t.PT = t.EN
	}
	if t.EN == "" {
		t.EN = t.PT
	}
	return nil
}

func both(s string) text { return text{PT: s, EN: s} }

// IsZero reports an empty text.
func (t text) IsZero() bool { return t.PT == "" && t.EN == "" }

// HTML renders the text for the page: one span per language when they differ.
func (t text) HTML() template.HTML {
	pt, en := template.HTMLEscapeString(t.PT), template.HTMLEscapeString(t.EN)
	if pt == en {
		return template.HTML(pt)
	}
	return template.HTML(`<span class="i-pt">` + pt + `</span><span class="i-en">` + en + `</span>`)
}

// defaultFooter follows the fixed part of the footer (version, source code,
// the optional part_of) when a domain defines no `footer:`.
var defaultFooter = []link{
	{Text: both("MIT")},
}

type group struct {
	Name    text   `yaml:"name"`
	Include []incl `yaml:"include"`
}

// incl is a selector entry: an exact name, "id:N", "glob:pattern", or the map
// {select|name|id|glob, label}. Everything normalizes to Select
// ("glob:..."/"id:..."/name).
type incl struct {
	Select string
	Label  string
}

func (i *incl) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		i.Select = strings.TrimSpace(node.Value)
		return nil
	}
	var m struct {
		Select string `yaml:"select"`
		Name   string `yaml:"name"`
		ID     int    `yaml:"id"`
		Glob   string `yaml:"glob"`
		Label  string `yaml:"label"`
	}
	if err := node.Decode(&m); err != nil {
		return err
	}
	i.Label = strings.TrimSpace(m.Label)
	switch {
	case m.Select != "":
		i.Select = strings.TrimSpace(m.Select)
	case m.Glob != "":
		i.Select = "glob:" + strings.TrimSpace(m.Glob)
	case m.ID != 0:
		i.Select = "id:" + strconv.Itoa(m.ID)
	case m.Name != "":
		i.Select = strings.TrimSpace(m.Name)
	}
	return nil
}

type server struct {
	db     *sql.DB
	tmpl   *template.Template
	cfgDir string

	mu      sync.RWMutex
	snap    snapshot
	configs map[string]*domainConfig // key = lowercased hostname
}

func main() {
	dbPath := env("KUMA_DB", "/opt/uptimekuma/data/kuma.db")
	listen := env("LISTEN", "127.0.0.1:3002")
	cfgDir := env("CONFIG_DIR", "/opt/kuma-sla/domains")
	refresh := 60 * time.Second

	db, err := openDB(dbPath)
	if err != nil {
		log.Fatalf("open db (%s): %v", dbPath, err)
	}

	s := &server{db: db, cfgDir: cfgDir, tmpl: template.Must(template.New("page").Funcs(tmplFuncs).Parse(pageHTML))}
	s.reload() // first synchronous load (data + configs)

	go func() {
		t := time.NewTicker(refresh)
		defer t.Stop()
		for range t.C {
			s.reload()
		}
	}()

	log.Printf("kuma-sla listening on %s (db=%s, config=%s)", listen, dbPath, cfgDir)
	srv := &http.Server{Addr: listen, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// handler is every route, behind securityHeaders.
func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.PingContext(r.Context()); err != nil {
			log.Printf("healthz: %v", err)
			http.Error(w, "db down", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	assets, err := fs.Sub(assetFS, "assets")
	if err != nil {
		log.Fatalf("assets: %v", err)
	}
	files := http.StripPrefix("/assets/", http.FileServerFS(assets))
	mux.Handle("/assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // no directory listings
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		files.ServeHTTP(w, r)
	}))
	notes := relnotes.PageOptions{
		App: "kuma-sla", Version: version, LangKey: "kuma-sla-lang",
		Source: "https://gitlab.gutocarvalho.net/open/gcn/kuma-sla",
		Style:  notesStyle(),
	}
	relnotes.Register(mux, notes, releases)
	mux.HandleFunc("/", s.handleIndex)
	return securityHeaders(contentSecurityPolicy(s.tmpl, notes), mux)
}

// notesStyle is the CSS of the release notes page: the same two stylesheets as
// the main page, inlined (relnotes takes CSS, not a link), with the font URLs
// made absolute since that page lives at /release-notes.
func notesStyle() string {
	var b strings.Builder
	for _, f := range []string{"assets/style.css", "assets/kuma-sla.css"} {
		css, err := assetFS.ReadFile(f)
		if err != nil {
			log.Fatalf("assets: %v", err)
		}
		b.Write(css)
		b.WriteByte('\n')
	}
	return strings.ReplaceAll(b.String(), "url('fonts/", "url('/assets/fonts/")
}

var inlineRe = regexp.MustCompile(`(?s)<(script|style)>(.*?)</(?:script|style)>`)

// contentSecurityPolicy allows, besides same-origin files (an edge may inject
// a script and its CSS from the site's own origin), only the exact inline
// <script> and <style> blocks of our two pages, by hash. Those blocks do not
// depend on the data, so they are hashed once from a page rendered with no
// monitors; a style="" attribute or any other inline code is refused.
func contentSecurityPolicy(tmpl *template.Template, notes relnotes.PageOptions) string {
	var page strings.Builder
	if err := tmpl.Execute(&page, buildView("example.org", snapshot{}, nil, "")); err != nil {
		log.Fatalf("template: %v", err)
	}
	rec := httptest.NewRecorder()
	relnotes.PageHandler(notes, releases).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/release-notes", nil))
	src := map[string][]string{}
	seen := map[string]bool{}
	for _, m := range inlineRe.FindAllStringSubmatch(page.String()+rec.Body.String(), -1) {
		sum := sha256.Sum256([]byte(m[2]))
		h := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		if !seen[m[1]+h] {
			seen[m[1]+h] = true
			src[m[1]] = append(src[m[1]], h)
		}
	}
	return "default-src 'none'; script-src 'self' " + strings.Join(src["script"], " ") +
		"; style-src 'self' " + strings.Join(src["style"], " ") +
		"; img-src 'self' data:; font-src 'self'; connect-src 'self'" +
		"; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

func securityHeaders(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// openDB opens Kuma's SQLite database read-only: mode=ro and query_only, so
// kuma-sla can never write to it (TestComputeFromKumaDB checks a write fails).
func openDB(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ---- render ----

type viewRow struct {
	Label string
	Today *float64
	SLA   map[string]*float64
	Cur   *float64 // the selected window
}

// Perfect reports whether the row is exactly 100% (no down beats at all) in
// today and in every window that has data, with at least 30 days of history
// (so a brand-new monitor never earns the highlight).
func (r viewRow) Perfect() bool {
	if r.SLA["7d"] == nil || r.SLA["30d"] == nil {
		return false
	}
	for _, v := range append([]*float64{r.Today}, slaValues(r.SLA)...) {
		if v != nil && *v < 100 {
			return false
		}
	}
	return true
}

func slaValues(m map[string]*float64) []*float64 {
	out := make([]*float64, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

type viewGroup struct {
	Name text
	Rows []viewRow
}
type view struct {
	Title     text
	Subtitle  text
	Host      string
	Theme     string // themeBolha or themeGCN (the domain's default)
	PartOf    *link  // optional "part of …" footer link
	NoSwitch  bool   // hide the theme switch
	Window    string // the selected window key (windows[0] unless ?w= picks another)
	Days      int    // its length in days
	Count     int    // total services shown
	Measured  int    // services with data in the selected window
	Avg       *float64
	High      int // >= 99.9% in the selected window
	Low       int // < 99% in the selected window
	Generated time.Time
	Groups    []viewGroup
	Footer    []link
	Failed    bool
}

// windowDays returns the length of a window key, or 0 when it is not one.
func windowDays(key string) int {
	for _, w := range windows {
		if w.Key == key {
			return w.Days
		}
	}
	return 0
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	host := strings.ToLower(r.Host)
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}

	s.mu.RLock()
	snap := s.snap
	cfg := s.configs[host]
	s.mu.RUnlock()

	v := buildView(host, snap, cfg, r.URL.Query().Get("w"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.Execute(w, v); err != nil {
		log.Printf("template: %v", err)
	}
}

// buildView resolves the domain config against the snapshot for one window
// (an unknown or empty key means the first window). With no config it lists
// every active monitor (fallback).
func buildView(host string, snap snapshot, cfg *domainConfig, win string) view {
	v := view{Host: host, Generated: snap.Generated, Failed: snap.Failed, Footer: defaultFooter, Theme: themeBolha}
	v.Window, v.Days = win, windowDays(win)
	if v.Days == 0 {
		v.Window, v.Days = windows[0].Key, windows[0].Days
	}
	if cfg == nil {
		v.Title = both("SLA · " + host)
		v.Subtitle = text{PT: "todos os monitores (sem configuração para este domínio)", EN: "all monitors (no config for this domain)"}
		rows := make([]viewRow, 0, len(snap.Services))
		for i := range snap.Services {
			rows = append(rows, rowFrom(&snap.Services[i], "", "", v.Window))
		}
		v.Groups = []viewGroup{{Rows: rows}}
		v.Count = len(rows)
		v.summarize()
		return v
	}
	if t := strings.ToLower(strings.TrimSpace(cfg.Theme)); t == themeBolha || t == themeGCN {
		v.Theme = t
	}
	v.NoSwitch = cfg.Switch != nil && !*cfg.Switch
	if cfg.PartOf != nil && !cfg.PartOf.Text.IsZero() {
		v.PartOf = cfg.PartOf
	}
	v.Title = cfg.Title
	if v.Title.IsZero() {
		v.Title = both("SLA · " + host)
	}
	v.Subtitle = cfg.Subtitle
	if len(cfg.Footer) > 0 {
		v.Footer = cfg.Footer
	}

	groups := cfg.Groups
	if len(groups) == 0 && len(cfg.Include) > 0 {
		groups = []group{{Include: cfg.Include}}
	}
	seen := map[int]bool{}
	for _, g := range groups {
		vg := viewGroup{Name: g.Name}
		for _, in := range g.Include {
			matches := snap.resolve(in.Select)
			label := ""
			if len(matches) == 1 {
				label = in.Label // a label only makes sense for a single match
			}
			for _, svc := range matches {
				if seen[svc.ID] {
					continue
				}
				seen[svc.ID] = true
				vg.Rows = append(vg.Rows, rowFrom(svc, label, cfg.LabelBy, v.Window))
			}
		}
		if len(vg.Rows) > 0 || !g.Name.IsZero() {
			v.Groups = append(v.Groups, vg)
			v.Count += len(vg.Rows)
		}
	}
	v.summarize()
	return v
}

// summarize fills the numbers at the top of the page for the selected window:
// the plain mean of the services that have data in it, and how many are at
// or above 99.9% and under 99%.
func (v *view) summarize() {
	var sum float64
	for _, g := range v.Groups {
		for _, r := range g.Rows {
			if r.Cur == nil {
				continue
			}
			v.Measured++
			sum += *r.Cur
			switch {
			case *r.Cur >= 99.9:
				v.High++
			case *r.Cur < 99:
				v.Low++
			}
		}
	}
	if v.Measured > 0 {
		avg := sum / float64(v.Measured)
		v.Avg = &avg
	}
}

// rowFrom builds a table row. An explicit YAML label always wins; otherwise the
// label is the monitor's host (when labelBy == "host" and a target exists) or its name.
func rowFrom(s *Service, explicit, labelBy, win string) viewRow {
	label := explicit
	if label == "" {
		if labelBy == "host" && s.Target != "" {
			label = s.Target
		} else {
			label = s.Name
		}
	}
	return viewRow{Label: label, Today: s.Today, SLA: s.SLA, Cur: s.SLA[win]}
}

// resolve returns the services matching a selector (exact name / id:N / glob:pattern).
func (snap snapshot) resolve(sel string) []*Service {
	sel = strings.TrimSpace(sel)
	switch {
	case strings.HasPrefix(sel, "id:"):
		if id, err := strconv.Atoi(strings.TrimPrefix(sel, "id:")); err == nil {
			if s := snap.byID[id]; s != nil {
				return []*Service{s}
			}
		}
		return nil
	case strings.HasPrefix(sel, "glob:"):
		pat := strings.ToLower(strings.TrimPrefix(sel, "glob:"))
		var out []*Service
		for i := range snap.Services {
			if ok, _ := filepath.Match(pat, strings.ToLower(snap.Services[i].Name)); ok {
				out = append(out, &snap.Services[i])
			}
		}
		return out // Services is already sorted by name
	default:
		if s := snap.byName[strings.ToLower(sel)]; s != nil {
			return []*Service{s}
		}
		return nil
	}
}

// ---- load (data + configs) ----

func (s *server) reload() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfgs := s.loadConfigs()
	s.mu.Lock()
	s.configs = cfgs
	s.mu.Unlock()

	snap, err := s.compute(ctx)
	if err != nil {
		log.Printf("compute: %v", err)
		s.mu.Lock()
		s.snap.Failed = true
		s.snap.Generated = time.Now()
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
}

func (s *server) loadConfigs() map[string]*domainConfig {
	out := map[string]*domainConfig{}
	entries, err := os.ReadDir(s.cfgDir)
	if err != nil {
		return out // no config dir -> fall back to listing everything
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.cfgDir, name)) // #nosec G304 -- a *.yaml entry listed by ReadDir of the operator's CONFIG_DIR
		if err != nil {
			log.Printf("config %s: %v", name, err)
			continue
		}
		var c domainConfig
		if err := yaml.Unmarshal(b, &c); err != nil {
			log.Printf("config %s: invalid yaml: %v", name, err)
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(name, ".yml"), ".yaml"))
		out[host] = &c
	}
	return out
}

func (s *server) compute(ctx context.Context) (snapshot, error) {
	now := time.Now().UTC()

	rows, err := s.db.QueryContext(ctx, `SELECT id, name, url, hostname, port FROM monitor WHERE active=1 ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return snapshot{}, fmt.Errorf("monitors: %w", err)
	}
	snap := snapshot{byID: map[int]*Service{}, byName: map[string]*Service{}}
	for rows.Next() {
		var id int
		var name string
		var url, hostname sql.NullString
		var port sql.NullInt64
		if err := rows.Scan(&id, &name, &url, &hostname, &port); err != nil {
			rows.Close()
			return snapshot{}, err
		}
		snap.Services = append(snap.Services, Service{
			ID:     id,
			Name:   name,
			Target: deriveTarget(url.String, hostname.String, port.Int64),
			SLA:    map[string]*float64{},
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snapshot{}, err
	}
	for i := range snap.Services {
		sv := &snap.Services[i]
		snap.byID[sv.ID] = sv
		snap.byName[strings.ToLower(sv.Name)] = sv
	}

	// long windows from stat_daily (conditional aggregation in a single pass)
	var sb strings.Builder
	for _, w := range windows {
		th := now.AddDate(0, 0, -w.Days).Unix()
		fmt.Fprintf(&sb, ",SUM(CASE WHEN timestamp>=%d THEN up ELSE 0 END) AS up_%s"+
			",SUM(CASE WHEN timestamp>=%d THEN down ELSE 0 END) AS down_%s", th, w.Key, th, w.Key)
	}
	// #nosec G202 -- sb holds only the fixed window keys and int64 thresholds formatted above, no input
	q := "SELECT monitor_id, MIN(timestamp)" + sb.String() + " FROM stat_daily GROUP BY monitor_id"
	drows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return snapshot{}, fmt.Errorf("stat_daily: %w", err)
	}
	for drows.Next() {
		vals := make([]any, 2+2*len(windows))
		var mid int
		var first sql.NullInt64
		vals[0] = &mid
		vals[1] = &first
		cells := make([]sql.NullInt64, 2*len(windows))
		for i := range cells {
			vals[i+2] = &cells[i]
		}
		if err := drows.Scan(vals...); err != nil {
			drows.Close()
			return snapshot{}, err
		}
		sv, ok := snap.byID[mid]
		if !ok {
			continue
		}
		for i, w := range windows {
			// A window is only reported once the monitor's history covers it;
			// otherwise a monitor created yesterday would show "100% over 1y".
			// Two days of slack absorb day-boundary rounding and retention pruning.
			if !first.Valid || first.Int64 > now.AddDate(0, 0, -w.Days+coverageSlackDays).Unix() {
				continue // stays nil -> rendered as "—" (no data)
			}
			sv.SLA[w.Key] = pct(cells[2*i].Int64, cells[2*i+1].Int64)
		}
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return snapshot{}, err
	}

	// "today" from heartbeat (UTC). status: 1=up, 0=down, 2=pending, 3=maintenance
	startToday := now.Format("2006-01-02") + " 00:00:00"
	hrows, err := s.db.QueryContext(ctx, `
		SELECT monitor_id,
		       SUM(CASE WHEN status=1 THEN 1 ELSE 0 END) AS up,
		       SUM(CASE WHEN status=0 THEN 1 ELSE 0 END) AS down
		FROM heartbeat WHERE time >= ? GROUP BY monitor_id`, startToday)
	if err != nil {
		return snapshot{}, fmt.Errorf("heartbeat: %w", err)
	}
	for hrows.Next() {
		var mid int
		var up, down sql.NullInt64
		if err := hrows.Scan(&mid, &up, &down); err != nil {
			hrows.Close()
			return snapshot{}, err
		}
		if sv, ok := snap.byID[mid]; ok {
			sv.Today = pct(up.Int64, down.Int64)
		}
	}
	hrows.Close()
	if err := hrows.Err(); err != nil {
		return snapshot{}, err
	}

	sort.SliceStable(snap.Services, func(i, j int) bool {
		return strings.ToLower(snap.Services[i].Name) < strings.ToLower(snap.Services[j].Name)
	})
	snap.Generated = time.Now()
	return snap, nil
}

// deriveTarget builds the "host" label for a monitor: the hostname[:port] for
// port/ping monitors, or the host parsed from the URL for HTTP monitors. Returns
// "" when neither is available (the caller then falls back to the monitor name).
func deriveTarget(rawURL, hostname string, port int64) string {
	if hostname != "" {
		if port != 0 {
			return hostname + ":" + strconv.FormatInt(port, 10)
		}
		return hostname
	}
	if rawURL != "" {
		if u, err := neturl.Parse(rawURL); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return ""
}

// pct returns the uptime % or nil when there are no samples in the window.
func pct(up, down int64) *float64 {
	total := up + down
	if total == 0 {
		return nil
	}
	v := 100.0 * float64(up) / float64(total)
	return &v
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// band is the colour class of a percentage: 100% green, 99–<100 blue,
// 95–<99 amber, <95 red, no data faint.
func band(v *float64) string {
	switch {
	case v == nil:
		return "v-none"
	case *v >= 100:
		return "v-ok"
	case *v >= 99:
		return "v-hi"
	case *v >= 95:
		return "v-warn"
	default:
		return "v-bad"
	}
}

// pctHTML renders a percentage with three decimals in both languages
// (decimal comma in Portuguese), or "—" when there is no data.
func pctHTML(v *float64, decimals int) template.HTML {
	if v == nil {
		return "—"
	}
	en := strconv.FormatFloat(*v, 'f', decimals, 64) + "%"
	pt := strings.Replace(en, ".", ",", 1)
	return template.HTML(`<span class="i-pt">` + pt + `</span><span class="i-en">` + en + `</span>`)
}

// barClass is the width class of the bar: 99% (or less) empty, 100% full,
// in steps of 5, rounded down so that only 100% draws a full bar.
func barClass(v *float64) string {
	if v == nil {
		return "w0"
	}
	w := math.Floor((*v-99)*20+1e-9) * 5 // (v-99)*100, down to a multiple of 5
	return "w" + strconv.Itoa(int(math.Max(0, math.Min(100, w))))
}

var tmplFuncs = template.FuncMap{
	"windows": func() []string {
		out := make([]string, 0, len(windows))
		for _, w := range windows {
			out = append(out, w.Key)
		}
		return out
	},
	"days":    windowDays,
	"first":   func(key string) bool { return key == windows[0].Key },
	"band":    band,
	"pct":     func(v *float64) template.HTML { return pctHTML(v, 3) },
	"pct2":    func(v *float64) template.HTML { return pctHTML(v, 2) },
	"bar":     barClass,
	"version": func() string { return version },
	"fmtTime": func(t time.Time) string { return t.Local().Format("02/01/2006 15:04 MST") },
}

// pageHTML is the page template (templates/page.html).
//
//go:embed templates/page.html
var pageHTML string
