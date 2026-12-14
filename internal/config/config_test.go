package config

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func parse(t *testing.T, args string, e map[string]string) (*Config, error) {
	t.Helper()
	return Parse(strings.Fields(args), env(e), io.Discard)
}

const g = "--project p --region r "

func cpu(p int, target float64) Signal {
	return Signal{Metric: MetricCPU, Percentile: p, Target: target}
}

func TestParseValid(t *testing.T) {
	tests := []struct {
		name string
		args string
		want []Service
	}{
		{
			name: "first --service optional, built-in defaults",
			args: g + "api --p50 60 --max 5",
			want: []Service{{Name: "api", Signals: []Signal{cpu(50, 60)}, Min: 1, Max: 5, StepUp: 2, StepDown: 1, Window: 5 * time.Minute}},
		},
		{
			name: "example from the design discussion",
			args: g + "--service svc-1 --p50 60 --min 2 --max 5 --max-step 1 --service svc-2 --p95 90 --max 8 --max-step-up 1 --max-step-down 5",
			want: []Service{
				{Name: "svc-1", Signals: []Signal{cpu(50, 60)}, Min: 2, Max: 5, StepUp: 1, StepDown: 1, Window: 5 * time.Minute},
				{Name: "svc-2", Signals: []Signal{cpu(95, 90)}, Min: 1, Max: 8, StepUp: 1, StepDown: 5, Window: 5 * time.Minute},
			},
		},
		{
			name: "equals syntax and several percentiles sorted",
			args: g + "--service=api --p95=90 --p50=60 --max=10 --window=10m",
			want: []Service{{Name: "api", Signals: []Signal{cpu(50, 60), cpu(95, 90)}, Min: 1, Max: 10, StepUp: 2, StepDown: 1, Window: 10 * time.Minute}},
		},
		{
			name: "shared defaults; service targets replace default targets",
			args: g + "--min 2 --max 10 --max-step 1 --p95 80 api --service worker --p50 60 --max 5 --max-step-down 3",
			want: []Service{
				{Name: "api", Signals: []Signal{cpu(95, 80)}, Min: 2, Max: 10, StepUp: 1, StepDown: 1, Window: 5 * time.Minute},
				{Name: "worker", Signals: []Signal{cpu(50, 60)}, Min: 2, Max: 5, StepUp: 1, StepDown: 3, Window: 5 * time.Minute},
			},
		},
		{
			name: "service --max-step overrides default --max-step-down",
			args: g + "--max-step-down 4 --p50 60 --max 9 api --max-step 1",
			want: []Service{{Name: "api", Signals: []Signal{cpu(50, 60)}, Min: 1, Max: 9, StepUp: 1, StepDown: 1, Window: 5 * time.Minute}},
		},
		{
			name: "specific step beats --max-step regardless of order",
			args: g + "api --max-step-down 3 --max-step 1 --p50 60 --max 9",
			want: []Service{{Name: "api", Signals: []Signal{cpu(50, 60)}, Min: 1, Max: 9, StepUp: 1, StepDown: 3, Window: 5 * time.Minute}},
		},
		{
			name: "bool global before service name",
			args: g + "--dry-run api --p50 60 --max 3",
			want: []Service{{Name: "api", Signals: []Signal{cpu(50, 60)}, Min: 1, Max: 3, StepUp: 2, StepDown: 1, Window: 5 * time.Minute}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parse(t, tt.args, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(cfg.Services, tt.want) {
				t.Errorf("services:\n got %+v\nwant %+v", cfg.Services, tt.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, args, wantErr string
	}{
		{"no services", g + "--p50 60 --max 5", "no services defined"},
		{"no target", g + "api --max 5", "no scaling target"},
		{"no max", g + "api --p50 60", "--max is required"},
		{"min zero", g + "api --p50 60 --min 0 --max 5", "scale to zero is not supported"},
		{"max below min", g + "api --p50 60 --min 5 --max 2", "must be >= --min"},
		{"target above 100", g + "api --p50 101 --max 5", "1..100"},
		{"target zero", g + "api --p50 0 --max 5", "1..100"},
		{"target float", g + "api --p50 60.5 --max 5", "invalid argument"},
		{"percentile 100", g + "api --p100 60 --max 5", "unknown flag: --p100"},
		{"percentile 0", g + "api --p0 60 --max 5", "unknown flag: --p0"},
		{"duplicate option", g + "api --p50 60 --p50 70 --max 5", "more than once"},
		{"duplicate service", g + "api --p50 60 --max 5 --service api --p50 60 --max 5", "defined more than once"},
		{"stray positional", g + "api --p50 60 --max 5 worker", `unexpected argument "worker"`},
		{"missing value makes bad name", g + "--min 2 --max", "flag needs an argument"},
		{"numeric service name", g + "--max-step 60 1 --p50 60", "invalid service name"},
		{"dangling --service", g + "api --p50 60 --max 5 --service", "missing service name"},
		{"bad window", g + "api --p50 60 --max 5 --window 30s", "at least 1m"},
		{"step zero", g + "api --p50 60 --max 5 --max-step-up 0", "step up must be >= 1"},
		{"dry-run true as word", g + "--dry-run true api --p50 60 --max 5", "--dry-run=true"},
		{"no project", "--region r api --p50 60 --max 5", "--project"},
		{"uppercase name", g + "Api --p50 60 --max 5", "invalid service name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, tt.args, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestEnvFallback(t *testing.T) {
	e := map[string]string{"PROJECT_ID": "envp", "REGION": "envr", "DRY_RUN": "true", "LOG_LEVEL": "DEBUG"}
	cfg, err := parse(t, "api --p50 60 --max 5", e)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != "envp" || cfg.Region != "envr" || !cfg.DryRun || cfg.LogLevel != "debug" {
		t.Errorf("env not applied: %+v", cfg)
	}

	cfg, err = parse(t, "--project flagp --dry-run=false api --p50 60 --max 5", e)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != "flagp" || cfg.DryRun {
		t.Errorf("flags must win over env: %+v", cfg)
	}

	if _, err := parse(t, "api --p50 60 --max 5", map[string]string{"PROJECT_ID": "p", "REGION": "r", "DRY_RUN": "maybe"}); err == nil {
		t.Error("expected invalid DRY_RUN error")
	}
}

func TestGlobalsAnywhere(t *testing.T) {
	cfg, err := parse(t, "--project p api --p50 60 --max 5 --region r --service w --p95 90 --max 3 --dry-run --print-config", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "r" || !cfg.DryRun || !cfg.PrintConfig || len(cfg.Services) != 2 {
		t.Errorf("globals after services not applied: %+v", cfg)
	}
	// A global set after a service still beats the env fallback.
	cfg, err = parse(t, "api --p50 60 --max 5 --project flagp", map[string]string{"PROJECT_ID": "envp", "REGION": "r"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != "flagp" {
		t.Errorf("project = %q, want flagp", cfg.Project)
	}
}

func TestVersionShortCircuits(t *testing.T) {
	cfg, err := parse(t, "--version", nil)
	if err != nil || !cfg.Version {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}

func TestScalerArgsEnv(t *testing.T) {
	cfg, err := parse(t, "", map[string]string{"SCALER_ARGS": "--project p --region r api --p50 60 --max 5"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Services) != 1 || cfg.Services[0].Name != "api" {
		t.Errorf("SCALER_ARGS not used: %+v", cfg)
	}
}

func TestHelp(t *testing.T) {
	var b strings.Builder
	_, err := Parse([]string{"--help"}, env(nil), &b)
	if !errors.Is(err, ErrHelp) {
		t.Fatalf("err = %v, want ErrHelp", err)
	}
	out := b.String()
	for _, s := range []string{"--pNN", "--max-step-down", "--project"} {
		if !strings.Contains(out, s) {
			t.Errorf("usage missing %q", s)
		}
	}
	if strings.Contains(out, "--p95 int") {
		t.Error("individual --pNN flags should be hidden")
	}
}

func FuzzParse(f *testing.F) {
	f.Add(g + "api --p50 60 --max 5 --service w --p95 90 --max 3")
	f.Add("--min 2 x --service")
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = Parse(strings.Fields(s), env(nil), io.Discard) // must not panic
	})
}
