// Package metrics reads Cloud Run metrics from Cloud Monitoring.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"time"

	monitoring "google.golang.org/api/monitoring/v3"
	"google.golang.org/api/option"
)

// CPUMetric is the per-instance CPU utilization distribution (values 0..1).
const CPUMetric = "run.googleapis.com/container/cpu/utilizations"

// ErrNoData means the metric had no samples in the window.
var ErrNoData = errors.New("no metric data in window")

// Source queries Cloud Monitoring.
type Source struct {
	svc     *monitoring.Service
	project string
	region  string
	now     func() time.Time
}

// NewSource creates a client using Application Default Credentials.
func NewSource(ctx context.Context, project, region string, opts ...option.ClientOption) (*Source, error) {
	opts = append([]option.ClientOption{option.WithScopes(monitoring.MonitoringReadScope)}, opts...)
	svc, err := monitoring.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("monitoring client: %w", err)
	}
	return &Source{svc: svc, project: project, region: region, now: time.Now}, nil
}

// CPU returns the CPU utilization distribution of all instances of a service
// over the last window, as a single histogram (bucket counts summed across
// instances and revisions). One API call serves every percentile.
func (s *Source) CPU(ctx context.Context, service string, window time.Duration) (Distribution, error) {
	end := s.now().UTC().Truncate(time.Second)
	start := end.Add(-window)
	filter := fmt.Sprintf(
		`metric.type=%q AND resource.type="cloud_run_revision" AND resource.labels.service_name=%q AND resource.labels.location=%q`,
		CPUMetric, service, s.region)

	call := s.svc.Projects.TimeSeries.List("projects/" + s.project).
		Filter(filter).
		IntervalStartTime(start.Format(time.RFC3339)).
		IntervalEndTime(end.Format(time.RFC3339)).
		AggregationAlignmentPeriod(fmt.Sprintf("%ds", int64(window/time.Second))).
		AggregationPerSeriesAligner("ALIGN_DELTA").
		AggregationCrossSeriesReducer("REDUCE_SUM").
		Context(ctx)

	var merged Distribution
	err := call.Pages(ctx, func(resp *monitoring.ListTimeSeriesResponse) error {
		for _, ts := range resp.TimeSeries {
			for _, pt := range ts.Points {
				if pt.Value == nil || pt.Value.DistributionValue == nil {
					return fmt.Errorf("unexpected value type for %s (expected distribution)", CPUMetric)
				}
				d, err := FromAPI(pt.Value.DistributionValue)
				if err != nil {
					return err
				}
				if err := merged.Merge(d); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return Distribution{}, fmt.Errorf("list time series: %w", err)
	}
	if merged.Total == 0 {
		return Distribution{}, ErrNoData
	}
	return merged, nil
}

// InstanceMetric is the number of instances per state (active, idle).
const InstanceMetric = "run.googleapis.com/container/instance_count"

// Instances returns the most recent observed instance count of a service
// (all states, all revisions). Used to evaluate services that are not in
// manual scaling mode, e.g. in dry-run.
func (s *Source) Instances(ctx context.Context, service string) (int64, error) {
	end := s.now().UTC().Truncate(time.Second)
	start := end.Add(-5 * time.Minute)
	filter := fmt.Sprintf(
		`metric.type=%q AND resource.type="cloud_run_revision" AND resource.labels.service_name=%q AND resource.labels.location=%q`,
		InstanceMetric, service, s.region)
	resp, err := s.svc.Projects.TimeSeries.List("projects/" + s.project).
		Filter(filter).
		IntervalStartTime(start.Format(time.RFC3339)).
		IntervalEndTime(end.Format(time.RFC3339)).
		AggregationAlignmentPeriod("60s").
		AggregationPerSeriesAligner("ALIGN_MAX").
		AggregationCrossSeriesReducer("REDUCE_SUM").
		Context(ctx).Do()
	if err != nil {
		return 0, fmt.Errorf("list time series: %w", err)
	}
	// Points are newest first.
	if len(resp.TimeSeries) == 0 || len(resp.TimeSeries[0].Points) == 0 {
		return 0, ErrNoData
	}
	v := resp.TimeSeries[0].Points[0].Value
	if v == nil || v.Int64Value == nil {
		return 0, fmt.Errorf("unexpected value type for %s (expected int64)", InstanceMetric)
	}
	return *v.Int64Value, nil
}
