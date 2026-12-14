package metrics

import (
	"errors"
	"fmt"
	"math"
	"reflect"

	monitoring "google.golang.org/api/monitoring/v3"
)

// Distribution is a histogram with explicit bucket bounds.
//
// Bucket i covers [Bounds[i-1], Bounds[i]); bucket 0 is the underflow bucket
// (-inf, Bounds[0]) and the last bucket is the overflow bucket [Bounds[n-1], +inf).
// len(Counts) == len(Bounds)+1.
type Distribution struct {
	Bounds   []float64
	Counts   []int64
	Total    int64
	Min, Max float64 // observed range; HasRange reports whether it is known
	HasRange bool
}

// FromAPI converts a Cloud Monitoring distribution into a Distribution.
func FromAPI(d *monitoring.Distribution) (Distribution, error) {
	if d == nil {
		return Distribution{}, errors.New("nil distribution")
	}
	bounds, err := bucketBounds(d.BucketOptions)
	if err != nil {
		return Distribution{}, err
	}
	counts := make([]int64, len(bounds)+1)
	if len(d.BucketCounts) > len(counts) {
		return Distribution{}, fmt.Errorf("distribution has %d bucket counts, bucket options allow %d", len(d.BucketCounts), len(counts))
	}
	var total int64
	for i, c := range d.BucketCounts { // trailing zero buckets may be omitted
		counts[i] = c
		total += c
	}
	out := Distribution{Bounds: bounds, Counts: counts, Total: total}
	if d.Range != nil && (d.Range.Min != 0 || d.Range.Max != 0) {
		out.Min, out.Max, out.HasRange = d.Range.Min, d.Range.Max, true
	}
	return out, nil
}

func bucketBounds(o *monitoring.BucketOptions) ([]float64, error) {
	switch {
	case o == nil:
		return nil, errors.New("distribution has no bucket options")
	case o.ExplicitBuckets != nil:
		return append([]float64(nil), o.ExplicitBuckets.Bounds...), nil
	case o.ExponentialBuckets != nil:
		e := o.ExponentialBuckets
		if e.NumFiniteBuckets < 1 || e.GrowthFactor <= 1 || e.Scale <= 0 {
			return nil, fmt.Errorf("invalid exponential buckets %+v", *e)
		}
		b := make([]float64, e.NumFiniteBuckets+1)
		for i := range b {
			b[i] = e.Scale * math.Pow(e.GrowthFactor, float64(i))
		}
		return b, nil
	case o.LinearBuckets != nil:
		l := o.LinearBuckets
		if l.NumFiniteBuckets < 1 || l.Width <= 0 {
			return nil, fmt.Errorf("invalid linear buckets %+v", *l)
		}
		b := make([]float64, l.NumFiniteBuckets+1)
		for i := range b {
			b[i] = l.Offset + l.Width*float64(i)
		}
		return b, nil
	}
	return nil, errors.New("unsupported bucket options")
}

// Merge adds other into d. Both must have identical bounds.
func (d *Distribution) Merge(other Distribution) error {
	if d.Bounds == nil && d.Total == 0 {
		*d = other.clone()
		return nil
	}
	if !reflect.DeepEqual(d.Bounds, other.Bounds) {
		return errors.New("cannot merge distributions with different buckets")
	}
	for i, c := range other.Counts {
		d.Counts[i] += c
	}
	d.Total += other.Total
	if other.HasRange {
		if !d.HasRange {
			d.Min, d.Max, d.HasRange = other.Min, other.Max, true
		} else {
			d.Min, d.Max = math.Min(d.Min, other.Min), math.Max(d.Max, other.Max)
		}
	}
	return nil
}

func (d Distribution) clone() Distribution {
	d.Bounds = append([]float64(nil), d.Bounds...)
	d.Counts = append([]int64(nil), d.Counts...)
	return d
}

// Percentile estimates the p-th percentile (0 < p < 100) by linear
// interpolation inside the bucket that contains the rank. Open-ended
// underflow/overflow buckets are closed with the observed range when known.
func (d Distribution) Percentile(p float64) (float64, error) {
	if p <= 0 || p >= 100 {
		return 0, fmt.Errorf("percentile %v out of range (0,100)", p)
	}
	if d.Total <= 0 {
		return 0, errors.New("empty distribution")
	}
	rank := p / 100 * float64(d.Total)
	var cum float64
	for i, c := range d.Counts {
		if c == 0 {
			continue
		}
		next := cum + float64(c)
		if next < rank {
			cum = next
			continue
		}
		lo, hi := d.bucketEdges(i)
		v := lo + (hi-lo)*(rank-cum)/float64(c)
		if d.HasRange {
			v = math.Max(d.Min, math.Min(d.Max, v))
		}
		return v, nil
	}
	// Floating-point slack: rank equals the total.
	_, hi := d.bucketEdges(d.lastNonEmpty())
	return hi, nil
}

func (d Distribution) lastNonEmpty() int {
	for i := len(d.Counts) - 1; i >= 0; i-- {
		if d.Counts[i] > 0 {
			return i
		}
	}
	return 0
}

func (d Distribution) bucketEdges(i int) (lo, hi float64) {
	n := len(d.Bounds)
	switch {
	case n == 0:
		if d.HasRange {
			return d.Min, d.Max
		}
		return 0, 0
	case i == 0: // underflow
		hi = d.Bounds[0]
		lo = hi
		if d.HasRange && d.Min < hi {
			lo = d.Min
		}
		return lo, hi
	case i >= n: // overflow
		lo = d.Bounds[n-1]
		hi = lo
		if d.HasRange && d.Max > lo {
			hi = d.Max
		}
		return lo, hi
	}
	return d.Bounds[i-1], d.Bounds[i]
}
