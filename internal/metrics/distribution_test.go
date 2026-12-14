package metrics

import (
	"math"
	"testing"

	monitoring "google.golang.org/api/monitoring/v3"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func linearDist(counts ...int64) *monitoring.Distribution {
	return &monitoring.Distribution{
		BucketOptions: &monitoring.BucketOptions{LinearBuckets: &monitoring.Linear{NumFiniteBuckets: 10, Width: 0.1, Offset: 0}},
		BucketCounts:  counts,
	}
}

func TestBucketLayouts(t *testing.T) {
	exp, err := bucketBounds(&monitoring.BucketOptions{ExponentialBuckets: &monitoring.Exponential{NumFiniteBuckets: 3, GrowthFactor: 2, Scale: 0.01}})
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0.01, 0.02, 0.04, 0.08}
	for i := range want {
		if !near(exp[i], want[i]) {
			t.Fatalf("exponential bounds = %v, want %v", exp, want)
		}
	}
	lin, _ := bucketBounds(&monitoring.BucketOptions{LinearBuckets: &monitoring.Linear{NumFiniteBuckets: 2, Width: 0.5, Offset: 0}})
	if len(lin) != 3 || lin[2] != 1 {
		t.Fatalf("linear bounds = %v", lin)
	}
	if _, err := bucketBounds(nil); err == nil {
		t.Fatal("expected error for nil options")
	}
}

func TestPercentileUniform(t *testing.T) {
	// 10 samples in each finite 10%-wide bucket (index 1..10); underflow/overflow empty.
	d, err := FromAPI(linearDist(0, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ p, want float64 }{{50, 0.5}, {95, 0.95}, {10, 0.1}, {1, 0.01}} {
		got, err := d.Percentile(tc.p)
		if err != nil || !near(got, tc.want) {
			t.Errorf("p%v = %v (%v), want %v", tc.p, got, err, tc.want)
		}
	}
}

func TestPercentileSkewedAndTrailingZerosOmitted(t *testing.T) {
	// 90 samples in [0.2,0.3), 10 in [0.9,1.0); counts after index 10 omitted.
	d, err := FromAPI(linearDist(0, 0, 0, 90, 0, 0, 0, 0, 0, 0, 10))
	if err != nil {
		t.Fatal(err)
	}
	p50, _ := d.Percentile(50)
	if !near(p50, 0.2+0.1*50.0/90) {
		t.Errorf("p50 = %v", p50)
	}
	p95, _ := d.Percentile(95)
	if !near(p95, 0.95) {
		t.Errorf("p95 = %v", p95)
	}
}

func TestPercentileUsesRangeForOpenBuckets(t *testing.T) {
	d := Distribution{Bounds: []float64{0.5}, Counts: []int64{0, 4}, Total: 4, Min: 0.6, Max: 1.0, HasRange: true}
	got, _ := d.Percentile(50)
	if !near(got, 0.75) { // [0.5,1.0] interpolated, then clamped to [0.6,1.0]
		t.Errorf("p50 = %v, want 0.75", got)
	}
	got, _ = d.Percentile(1)
	if !near(got, 0.6) {
		t.Errorf("p1 = %v, want clamp to range min 0.6", got)
	}
}

func TestMerge(t *testing.T) {
	a, _ := FromAPI(linearDist(0, 10))
	b, _ := FromAPI(linearDist(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10))
	var m Distribution
	if err := m.Merge(a); err != nil {
		t.Fatal(err)
	}
	if err := m.Merge(b); err != nil {
		t.Fatal(err)
	}
	if m.Total != 20 {
		t.Fatalf("total = %d", m.Total)
	}
	if a.Total != 10 {
		t.Fatal("merge mutated its source")
	}
	p50, _ := m.Percentile(50)
	if !near(p50, 0.1) {
		t.Errorf("p50 = %v, want 0.1", p50)
	}
	other := Distribution{Bounds: []float64{1}, Counts: []int64{1, 0}, Total: 1}
	if err := m.Merge(other); err == nil {
		t.Error("expected bucket mismatch error")
	}
}

func TestPercentileErrors(t *testing.T) {
	if _, err := (Distribution{}).Percentile(50); err == nil {
		t.Error("expected empty distribution error")
	}
	d, _ := FromAPI(linearDist(0, 1))
	for _, p := range []float64{0, 100, -1} {
		if _, err := d.Percentile(p); err == nil {
			t.Errorf("p%v: expected error", p)
		}
	}
	if _, err := FromAPI(linearDist(make([]int64, 13)...)); err == nil {
		t.Error("expected too-many-buckets error")
	}
}

// Real cpu/utilizations sample (100 linear buckets of 1%), with the values
// Cloud Monitoring's ALIGN_DELTA + REDUCE_PERCENTILE_* returned for it.
func TestPercentileMatchesCloudMonitoring(t *testing.T) {
	counts := make([]int64, 36)
	counts[25], counts[27], counts[28], counts[29], counts[34], counts[35] = 1, 1, 1, 1, 2, 2
	d, err := FromAPI(&monitoring.Distribution{
		BucketOptions: &monitoring.BucketOptions{LinearBuckets: &monitoring.Linear{NumFiniteBuckets: 100, Width: 0.01}},
		BucketCounts:  counts,
	})
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[float64]float64{50: 0.29, 95: 0.348, 99: 0.3496666666666667} {
		got, _ := d.Percentile(p)
		if math.Abs(got-want) > 1e-3 {
			t.Errorf("p%v = %v, Cloud Monitoring says %v", p, got, want)
		}
	}
}
