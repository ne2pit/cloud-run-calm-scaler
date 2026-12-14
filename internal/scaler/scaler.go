// Package scaler computes the desired instance count. It has no GCP
// dependencies and is fully deterministic.
package scaler

import "math"

// Limits are the per-service bounds and rate limits.
type Limits struct {
	Min, Max         int64
	StepUp, StepDown int64
}

// Signal is one observed metric value and its target, in the same unit.
type Signal struct {
	Name    string
	Current float64
	Target  float64
}

// SignalResult is the instance count a single signal asks for.
type SignalResult struct {
	Name    string  `json:"name"`
	Current float64 `json:"current"`
	Target  float64 `json:"target"`
	Desired int64   `json:"desired"`
}

// Reasons reported in Decision.Reason.
const (
	ReasonBelowMin     = "below-min"
	ReasonAboveMax     = "above-max"
	ReasonProportional = "proportional"
	ReasonCappedUp     = "capped-scale-up"
	ReasonCappedDown   = "capped-scale-down"
	ReasonClampedMin   = "clamped-to-min"
	ReasonClampedMax   = "clamped-to-max"
	ReasonNoChange     = "no-change"
)

// Decision is the outcome of one scaling cycle.
type Decision struct {
	Current int64          `json:"current"`
	Raw     int64          `json:"raw_desired"` // highest per-signal desired count, before limits
	Desired int64          `json:"desired"`     // final count
	Driver  string         `json:"driver"`      // signal that produced Raw
	Reason  string         `json:"reason"`
	Signals []SignalResult `json:"signals"`
}

// Changed reports whether the instance count should change.
func (d Decision) Changed() bool { return d.Desired != d.Current }

// CheckBounds returns a decision when current is outside [Min, Max]. Such a
// correction needs no metrics and is applied immediately, without step limits.
func CheckBounds(current int64, l Limits) (Decision, bool) {
	switch {
	case current < l.Min:
		return Decision{Current: current, Raw: l.Min, Desired: l.Min, Reason: ReasonBelowMin}, true
	case current > l.Max:
		return Decision{Current: current, Raw: l.Max, Desired: l.Max, Reason: ReasonAboveMax}, true
	}
	return Decision{}, false
}

// Calculate computes the desired count from one or more signals.
//
// Each signal asks for ceil(current * value / target) instances. The highest
// request wins, so any signal can scale up but scale-down needs all of them to
// agree. The result is then rate-limited by the step limits and clamped to
// [Min, Max]. Current must be >= 1 (see CheckBounds).
func Calculate(current int64, signals []Signal, l Limits) Decision {
	d := Decision{Current: current, Raw: math.MinInt64}
	for _, s := range signals {
		want := proportional(current, s.Current, s.Target)
		d.Signals = append(d.Signals, SignalResult{Name: s.Name, Current: s.Current, Target: s.Target, Desired: want})
		if want > d.Raw {
			d.Raw, d.Driver = want, s.Name
		}
	}
	if len(signals) == 0 {
		d.Raw = current
	}

	desired, reason := d.Raw, ReasonProportional
	if desired > current+l.StepUp {
		desired, reason = current+l.StepUp, ReasonCappedUp
	}
	if desired < current-l.StepDown {
		desired, reason = current-l.StepDown, ReasonCappedDown
	}
	if desired < l.Min {
		desired, reason = l.Min, ReasonClampedMin
	}
	if desired > l.Max {
		desired, reason = l.Max, ReasonClampedMax
	}
	if desired == current && reason == ReasonProportional {
		reason = ReasonNoChange
	}
	d.Desired, d.Reason = desired, reason
	return d
}

// proportional returns ceil(current * value / target), tolerating float noise
// so that e.g. 3 instances at exactly target stay at 3.
func proportional(current int64, value, target float64) int64 {
	if target <= 0 {
		return current
	}
	x := float64(current) * value / target
	return int64(math.Ceil(x - 1e-9))
}
