// Command scaler is a one-shot Cloud Run Job that slowly adjusts the manual
// instance count of Cloud Run services based on CPU utilization percentiles.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ne2pit/cloud-run-calm-scaler/internal/cloudrun"
	"github.com/ne2pit/cloud-run-calm-scaler/internal/config"
	"github.com/ne2pit/cloud-run-calm-scaler/internal/metrics"
	"github.com/ne2pit/cloud-run-calm-scaler/internal/scaler"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	cfg, err := config.Parse(os.Args[1:], os.Getenv, os.Stdout)
	if errors.Is(err, config.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		fmt.Fprintln(os.Stderr, "run with --help for usage")
		return 2
	}
	if cfg.Version {
		fmt.Println(version)
		return 0
	}
	if cfg.PrintConfig {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(cfg)
		return 0
	}

	log := newLogger(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Info("starting", "version", version, "project", cfg.Project, "region", cfg.Region,
		"dry_run", cfg.DryRun, "services", len(cfg.Services))

	cr, err := cloudrun.NewClient(ctx, cfg.Project, cfg.Region)
	if err != nil {
		log.Error("init failed", "err", err)
		return 1
	}
	src, err := metrics.NewSource(ctx, cfg.Project, cfg.Region)
	if err != nil {
		log.Error("init failed", "err", err)
		return 1
	}

	failed := 0
	for _, svc := range cfg.Services {
		l := log.With("service", svc.Name)
		l.Debug("effective config", "config", svc)
		if err := scaleService(ctx, l, cfg.DryRun, cr, src, svc); err != nil {
			l.Error("service failed", "err", err)
			failed++
		}
	}
	if failed > 0 {
		log.Error("finished with errors", "failed", failed, "total", len(cfg.Services))
		return 1
	}
	return 0
}

func scaleService(ctx context.Context, log *slog.Logger, dryRun bool, cr *cloudrun.Client, src *metrics.Source, svc config.Service) error {
	current, err := currentInstances(ctx, log, dryRun, cr, src, svc.Name)
	if err != nil {
		return err
	}
	limits := scaler.Limits{Min: svc.Min, Max: svc.Max, StepUp: svc.StepUp, StepDown: svc.StepDown}

	decision, outOfBounds := scaler.CheckBounds(current, limits)
	if !outOfBounds {
		signals, err := readSignals(ctx, log, src, svc)
		if err != nil {
			return err
		}
		decision = scaler.Calculate(current, signals, limits)
	}

	log.Info("scale decision",
		"current_instances", decision.Current,
		"raw_desired", decision.Raw,
		"desired_instances", decision.Desired,
		"driver", decision.Driver,
		"reason", decision.Reason,
		"signals", decision.Signals,
		"dry_run", dryRun,
	)
	if !decision.Changed() {
		return nil
	}
	if dryRun {
		log.Info("dry run: not patching")
		return nil
	}
	op, err := cr.SetInstances(ctx, svc.Name, decision.Desired)
	if err != nil {
		return err
	}
	log.Info("patched", "from", decision.Current, "to", decision.Desired, "operation", op)
	return nil
}

// currentInstances returns the manual instance count. In dry-run a service in
// automatic mode is evaluated using its observed instance count instead, so a
// service can be assessed before switching it to manual scaling.
func currentInstances(ctx context.Context, log *slog.Logger, dryRun bool, cr *cloudrun.Client, src *metrics.Source, service string) (int64, error) {
	st, err := cr.State(ctx, service)
	if err != nil {
		return 0, err
	}
	if st.Manual {
		return st.Count, nil
	}
	if !dryRun {
		return 0, fmt.Errorf("scaling mode is %s; switch to manual scaling first: gcloud run services update %s --scaling=<count>", st.Mode, service)
	}
	n, err := src.Instances(ctx, service)
	if errors.Is(err, metrics.ErrNoData) {
		return 0, fmt.Errorf("scaling mode is %s and no instance count data in the last 5m", st.Mode)
	}
	if err != nil {
		return 0, err
	}
	log.Warn("service is not in manual scaling mode; dry run uses the observed instance count", "scaling_mode", st.Mode, "observed_instances", n)
	return n, nil
}

func readSignals(ctx context.Context, log *slog.Logger, src *metrics.Source, svc config.Service) ([]scaler.Signal, error) {
	dist, err := src.CPU(ctx, svc.Name, svc.Window)
	if errors.Is(err, metrics.ErrNoData) {
		return nil, fmt.Errorf("no CPU data in the last %s; leaving instance count unchanged", svc.Window)
	}
	if err != nil {
		return nil, err
	}
	log.Debug("cpu distribution", "samples", dist.Total, "buckets", len(dist.Counts))

	out := make([]scaler.Signal, 0, len(svc.Signals))
	for _, s := range svc.Signals {
		v, err := dist.Percentile(float64(s.Percentile))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name(), err)
		}
		out = append(out, scaler.Signal{Name: s.Name(), Current: v * 100, Target: s.Target}) // fraction -> percent
	}
	return out, nil
}

// newLogger writes JSON logs using Cloud Logging's field names so that
// severity and message are recognized automatically.
func newLogger(level string) *slog.Logger {
	var lv slog.Level
	_ = lv.UnmarshalText([]byte(level))
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: lv,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.LevelKey:
				a.Key = "severity"
				if l, ok := a.Value.Any().(slog.Level); ok && l == slog.LevelWarn {
					a.Value = slog.StringValue("WARNING")
				}
			case slog.MessageKey:
				a.Key = "message"
			case slog.TimeKey:
				a.Value = slog.StringValue(a.Value.Time().UTC().Format(time.RFC3339Nano))
			}
			return a
		},
	})
	return slog.New(h)
}
