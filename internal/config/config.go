// Package config parses the scaler command line.
//
// Grammar:
//
//	scaler [GLOBAL | SERVICE_OPT]... [--service] NAME [SERVICE_OPT]... [--service NAME [SERVICE_OPT]...]...
//
// Service options placed before the first service name are defaults shared by
// every service. Options after a service name apply to that service only and
// override the defaults. Targets (--pNN) are replaced as a whole: a service
// that sets any target uses only its own targets.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

// ErrHelp is returned when --help was requested; usage has been written.
var ErrHelp = pflag.ErrHelp

// MetricCPU is the CPU utilization metric (run.googleapis.com/container/cpu/utilizations).
const MetricCPU = "cpu"

// Signal is one scaling target: keep the given percentile of a metric at Target.
// For CPU, Target is a percentage (1–100).
type Signal struct {
	Metric     string  `json:"metric"`
	Percentile int     `json:"percentile"`
	Target     float64 `json:"target"`
}

// Name returns a short identifier such as "cpu_p95".
func (s Signal) Name() string { return fmt.Sprintf("%s_p%d", s.Metric, s.Percentile) }

// Service holds the effective (merged and validated) settings of one target service.
type Service struct {
	Name     string        `json:"name"`
	Signals  []Signal      `json:"signals"`
	Min      int64         `json:"min"`
	Max      int64         `json:"max"`
	StepUp   int64         `json:"max_step_up"`
	StepDown int64         `json:"max_step_down"`
	Window   time.Duration `json:"window"`
}

// MarshalJSON renders Window as a duration string such as "5m0s".
func (s Service) MarshalJSON() ([]byte, error) {
	type plain Service
	return json.Marshal(struct {
		plain
		Window string `json:"window"`
	}{plain(s), s.Window.String()})
}

// Config is the full runtime configuration.
type Config struct {
	Project     string    `json:"project"`
	Region      string    `json:"region"`
	DryRun      bool      `json:"dry_run"`
	LogLevel    string    `json:"log_level"`
	PrintConfig bool      `json:"-"`
	Version     bool      `json:"-"`
	Services    []Service `json:"services"`
}

// Built-in defaults applied below the shared-defaults layer.
const (
	DefaultMin      = 1
	DefaultStepUp   = 2
	DefaultStepDown = 1
	DefaultWindow   = 5 * time.Minute
)

// Percentile range accepted by --pNN.
const (
	minPercentile = 1
	maxPercentile = 99
)

// serviceNameRe matches valid Cloud Run service names.
var serviceNameRe = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,47}[a-z0-9])?$`)

// Parse parses args (without the program name). getenv supplies environment
// fallbacks; usage is written to out when --help is given.
func Parse(args []string, getenv func(string) string, out io.Writer) (*Config, error) {
	if len(args) == 0 {
		if v := strings.TrimSpace(getenv("SCALER_ARGS")); v != "" {
			args = strings.Fields(v)
		}
	}
	for _, a := range args {
		if a == "--version" {
			return &Config{Version: true}, nil
		}
	}

	head, sections, err := split(args)
	if err != nil {
		return nil, err
	}

	// Head: global flags + shared service defaults, stopping at the first bare word.
	g := &globalOpts{changed: map[string]bool{}}
	headFS := newFlagSet("scaler", out)
	g.register(headFS)
	defaults := newServiceOpts(headFS)
	if err := headFS.Parse(head); err != nil {
		return nil, err
	}
	g.collect(headFS, g)

	// A bare word after the head options starts the first service (--service is optional there).
	if rest := headFS.Args(); len(rest) > 0 {
		sections = append([]section{{name: rest[0], args: rest[1:], implicit: true}}, sections...)
	}

	defLayer, err := defaults.layer()
	if err != nil {
		return nil, fmt.Errorf("defaults: %w", err)
	}

	var services []Service
	seen := map[string]bool{}
	for _, sec := range sections {
		svc, err := parseService(sec, defLayer, g, out)
		if err != nil {
			return nil, err
		}
		if seen[svc.Name] {
			return nil, fmt.Errorf("service %q: defined more than once", svc.Name)
		}
		seen[svc.Name] = true
		services = append(services, svc)
	}

	cfg := &Config{
		Project:     g.project,
		Region:      g.region,
		DryRun:      g.dryRun,
		LogLevel:    g.logLevel,
		PrintConfig: g.printConfig,
		Services:    services,
	}
	if err := applyEnv(cfg, g.changed, getenv); err != nil {
		return nil, err
	}

	if cfg.Project == "" {
		return nil, errors.New("--project (or PROJECT_ID) is required")
	}
	if cfg.Region == "" {
		return nil, errors.New("--region (or REGION) is required")
	}
	if len(cfg.Services) == 0 {
		return nil, errors.New("no services defined: add a service name, e.g. `my-api --p50 60 --max 10`")
	}
	return cfg, nil
}

// section is the raw argument list of one service.
type section struct {
	name     string
	args     []string
	implicit bool // first service given without --service
}

// split cuts args at every --service / --service=NAME token. Values of other
// options are numbers or durations, so --service is never a value.
func split(args []string) (head []string, sections []section, err error) {
	cur := (*section)(nil)
	for i := 0; i < len(args); i++ {
		a := args[i]
		var name string
		switch {
		case a == "--service":
			if i+1 >= len(args) {
				return nil, nil, errors.New("--service: missing service name")
			}
			i++
			name = args[i]
		case strings.HasPrefix(a, "--service="):
			name = strings.TrimPrefix(a, "--service=")
		default:
			if cur == nil {
				head = append(head, a)
			} else {
				cur.args = append(cur.args, a)
			}
			continue
		}
		sections = append(sections, section{name: name})
		cur = &sections[len(sections)-1]
	}
	return head, sections, nil
}

func parseService(sec section, defaults layer, g *globalOpts, out io.Writer) (Service, error) {
	if sec.implicit && (sec.name == "true" || sec.name == "false") {
		return Service{}, fmt.Errorf("unexpected %q: use --dry-run=%s for boolean options", sec.name, sec.name)
	}
	if !serviceNameRe.MatchString(sec.name) {
		hint := ""
		if sec.implicit {
			hint = " (the first bare word starts the first service; check for a missing option value or a global option placed after a service)"
		}
		return Service{}, fmt.Errorf("invalid service name %q: must be a Cloud Run service name%s", sec.name, hint)
	}
	fs := newFlagSet(sec.name, out)
	local := &globalOpts{}
	local.register(fs) // global options are accepted anywhere
	opts := newServiceOpts(fs)
	if err := fs.Parse(sec.args); err != nil {
		if errors.Is(err, ErrHelp) {
			return Service{}, err
		}
		return Service{}, fmt.Errorf("service %q: %w", sec.name, err)
	}
	g.collect(fs, local)
	if rest := fs.Args(); len(rest) > 0 {
		return Service{}, fmt.Errorf("service %q: unexpected argument %q (start another service with --service NAME)", sec.name, rest[0])
	}
	l, err := opts.layer()
	if err != nil {
		return Service{}, fmt.Errorf("service %q: %w", sec.name, err)
	}
	svc, err := resolve(sec.name, defaults, l)
	if err != nil {
		return Service{}, fmt.Errorf("service %q: %w", sec.name, err)
	}
	return svc, nil
}

// ---- global options ----

type globalOpts struct {
	project, region, logLevel string
	dryRun, printConfig       bool
	version                   bool
	changed                   map[string]bool
}

// collect copies the global options that were set on fs (bound to from) into g.
func (g *globalOpts) collect(fs *pflag.FlagSet, from *globalOpts) {
	fs.Visit(func(f *pflag.Flag) {
		switch f.Name {
		case "project":
			g.project = from.project
		case "region":
			g.region = from.region
		case "dry-run":
			g.dryRun = from.dryRun
		case "log-level":
			g.logLevel = from.logLevel
		case "print-config":
			g.printConfig = from.printConfig
		default:
			return
		}
		g.changed[f.Name] = true
	})
}

func (g *globalOpts) register(fs *pflag.FlagSet) {
	fs.StringVar(&g.project, "project", "", "GCP project ID (env PROJECT_ID)")
	fs.StringVar(&g.region, "region", "", "Cloud Run region (env REGION)")
	fs.BoolVar(&g.dryRun, "dry-run", false, "log decisions without changing services (env DRY_RUN)")
	fs.StringVar(&g.logLevel, "log-level", "info", "debug|info|warn|error (env LOG_LEVEL)")
	fs.BoolVar(&g.printConfig, "print-config", false, "print the effective configuration as JSON and exit")
	fs.BoolVar(&g.version, "version", false, "print version and exit")
}

func applyEnv(cfg *Config, changed map[string]bool, getenv func(string) string) error {
	if !changed["project"] {
		cfg.Project = getenv("PROJECT_ID")
	}
	if !changed["region"] {
		cfg.Region = getenv("REGION")
	}
	if !changed["dry-run"] {
		if v := getenv("DRY_RUN"); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("DRY_RUN: invalid boolean %q", v)
			}
			cfg.DryRun = b
		}
	}
	if !changed["log-level"] {
		if v := getenv("LOG_LEVEL"); v != "" {
			cfg.LogLevel = v
		}
	}
	switch strings.ToLower(cfg.LogLevel) {
	case "debug", "info", "warn", "error":
		cfg.LogLevel = strings.ToLower(cfg.LogLevel)
	default:
		return fmt.Errorf("invalid log level %q", cfg.LogLevel)
	}
	return nil
}

// ---- service options ----

type serviceOpts struct {
	fs                               *pflag.FlagSet
	min, max, step, stepUp, stepDown int64
	window                           time.Duration
	cpu                              [maxPercentile + 1]int
}

func newServiceOpts(fs *pflag.FlagSet) *serviceOpts {
	o := &serviceOpts{fs: fs}
	fs.Int64Var(&o.min, "min", 0, "minimum instances")
	fs.Int64Var(&o.max, "max", 0, "maximum instances (required)")
	fs.Int64Var(&o.step, "max-step", 0, "max instances added or removed per run (sets both directions)")
	fs.Int64Var(&o.stepUp, "max-step-up", 0, "max instances added per run")
	fs.Int64Var(&o.stepDown, "max-step-down", 0, "max instances removed per run")
	fs.DurationVar(&o.window, "window", 0, "metric window")
	for p := minPercentile; p <= maxPercentile; p++ {
		name := "p" + strconv.Itoa(p)
		fs.IntVar(&o.cpu[p], name, 0, "target CPU percent for percentile "+strconv.Itoa(p))
		_ = fs.MarkHidden(name)
	}
	// Show built-in defaults in --help (the zero values mean "not set").
	for name, def := range map[string]string{
		"min": strconv.Itoa(DefaultMin), "max-step-up": strconv.Itoa(DefaultStepUp),
		"max-step-down": strconv.Itoa(DefaultStepDown), "window": DefaultWindow.String(),
	} {
		fs.Lookup(name).DefValue = def
	}
	// Reject repeated options within one section instead of silently taking the last.
	fs.VisitAll(func(f *pflag.Flag) {
		if !isGlobal(f.Name) {
			f.Value = &onceValue{Value: f.Value, name: f.Name}
		}
	})
	return o
}

func isGlobal(name string) bool {
	switch name {
	case "project", "region", "dry-run", "log-level", "print-config", "version", "help":
		return true
	}
	return false
}

type onceValue struct {
	pflag.Value
	name string
	set  bool
}

func (o *onceValue) Set(s string) error {
	if o.set {
		return fmt.Errorf("--%s given more than once", o.name)
	}
	o.set = true
	return o.Value.Set(s)
}

// layer is a set of explicitly given service options; nil means "not set".
type layer struct {
	min, max, step, stepUp, stepDown *int64
	window                           *time.Duration
	signals                          []Signal // nil = not set
}

func (o *serviceOpts) layer() (layer, error) {
	var l layer
	ptr := func(name string, v int64) *int64 {
		if o.fs.Changed(name) {
			return &v
		}
		return nil
	}
	l.min = ptr("min", o.min)
	l.max = ptr("max", o.max)
	l.step = ptr("max-step", o.step)
	l.stepUp = ptr("max-step-up", o.stepUp)
	l.stepDown = ptr("max-step-down", o.stepDown)
	if o.fs.Changed("window") {
		w := o.window
		l.window = &w
	}
	for p := minPercentile; p <= maxPercentile; p++ {
		if !o.fs.Changed("p" + strconv.Itoa(p)) {
			continue
		}
		t := o.cpu[p]
		if t < 1 || t > 100 {
			return layer{}, fmt.Errorf("--p%d: CPU target must be an integer percent in 1..100, got %d", p, t)
		}
		l.signals = append(l.signals, Signal{Metric: MetricCPU, Percentile: p, Target: float64(t)})
	}
	sort.Slice(l.signals, func(i, j int) bool { return l.signals[i].Percentile < l.signals[j].Percentile })
	return l, nil
}

// resolve applies built-in defaults, then shared defaults, then service
// options. Within one layer --max-step is applied before the direction-specific
// options, so the more specific option wins.
func resolve(name string, layers ...layer) (Service, error) {
	s := Service{
		Name:     name,
		Min:      DefaultMin,
		StepUp:   DefaultStepUp,
		StepDown: DefaultStepDown,
		Window:   DefaultWindow,
	}
	maxSet := false
	for _, l := range layers {
		if l.min != nil {
			s.Min = *l.min
		}
		if l.max != nil {
			s.Max = *l.max
			maxSet = true
		}
		if l.step != nil {
			s.StepUp, s.StepDown = *l.step, *l.step
		}
		if l.stepUp != nil {
			s.StepUp = *l.stepUp
		}
		if l.stepDown != nil {
			s.StepDown = *l.stepDown
		}
		if l.window != nil {
			s.Window = *l.window
		}
		if l.signals != nil {
			s.Signals = l.signals
		}
	}

	switch {
	case len(s.Signals) == 0:
		return s, errors.New("no scaling target: add at least one --pNN, e.g. --p50 60")
	case !maxSet:
		return s, errors.New("--max is required")
	case s.Min < 1:
		return s, fmt.Errorf("--min must be >= 1 (scale to zero is not supported), got %d", s.Min)
	case s.Max < s.Min:
		return s, fmt.Errorf("--max (%d) must be >= --min (%d)", s.Max, s.Min)
	case s.StepUp < 1:
		return s, fmt.Errorf("max step up must be >= 1, got %d", s.StepUp)
	case s.StepDown < 1:
		return s, fmt.Errorf("max step down must be >= 1, got %d", s.StepDown)
	case s.Window < time.Minute:
		return s, fmt.Errorf("--window must be at least 1m, got %s", s.Window)
	case s.Window%time.Second != 0:
		return s, fmt.Errorf("--window must be whole seconds, got %s", s.Window)
	}
	return s, nil
}

func newFlagSet(name string, out io.Writer) *pflag.FlagSet {
	fs := pflag.NewFlagSet(name, pflag.ContinueOnError)
	fs.SortFlags = false
	fs.SetInterspersed(false) // stop at the first bare word (the next service name)
	fs.SetOutput(io.Discard)  // errors are returned, not printed
	fs.Usage = func() { printUsage(out) }
	return fs
}

func printUsage(w io.Writer) {
	g := newFlagSet("globals", io.Discard)
	(&globalOpts{}).register(g)
	s := newFlagSet("service", io.Discard)
	newServiceOpts(s)
	_, _ = fmt.Fprintf(w, `Usage:
  scaler [GLOBAL OPTIONS] [DEFAULT SERVICE OPTIONS] [--service] NAME [SERVICE OPTIONS] [--service NAME [SERVICE OPTIONS]]...

Service options before the first service name are defaults for every service.
Options after a service name apply to that service only. A service that sets
any --pNN uses only its own targets. Global options may appear anywhere.

Example:
  scaler --project my-proj --region europe-west1 --max-step 1 \
    api --p50 60 --min 2 --max 5 \
    --service worker --p95 90 --max 10 --max-step-down 5

Global options:
%s
Service options:
      --pNN int             target CPU percent (1..100) for percentile NN (1..99); repeatable with different NN
%s`, g.FlagUsages(), s.FlagUsages())
}
