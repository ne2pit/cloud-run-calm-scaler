package scaler

import "testing"

var lim = Limits{Min: 2, Max: 10, StepUp: 2, StepDown: 1}

func cpu(cur, target float64) Signal { return Signal{Name: "cpu_p50", Current: cur, Target: target} }

func TestCalculate(t *testing.T) {
	tests := []struct {
		name        string
		current     int64
		signals     []Signal
		limits      Limits
		wantRaw     int64
		wantDesired int64
		wantReason  string
	}{
		{"at target", 3, []Signal{cpu(60, 60)}, lim, 3, 3, ReasonNoChange},
		{"slightly above rounds up", 3, []Signal{cpu(61, 60)}, lim, 4, 4, ReasonProportional},
		{"2x spike capped", 4, []Signal{cpu(120, 60)}, lim, 8, 6, ReasonCappedUp},
		{"10x spike capped", 3, []Signal{cpu(600, 60)}, lim, 30, 5, ReasonCappedUp},
		{"idle capped down", 8, []Signal{cpu(5, 60)}, lim, 1, 7, ReasonCappedDown},
		{"step down then clamp to min", 3, []Signal{cpu(1, 60)}, Limits{Min: 2, Max: 10, StepUp: 2, StepDown: 5}, 1, 2, ReasonClampedMin},
		{"step up then clamp to max", 9, []Signal{cpu(100, 50)}, Limits{Min: 2, Max: 10, StepUp: 5, StepDown: 1}, 18, 10, ReasonClampedMax},
		{"within step", 5, []Signal{cpu(48, 60)}, lim, 4, 4, ReasonProportional},
		{"no signals keeps current", 5, nil, lim, 5, 5, ReasonNoChange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := Calculate(tt.current, tt.signals, tt.limits)
			if d.Raw != tt.wantRaw || d.Desired != tt.wantDesired || d.Reason != tt.wantReason {
				t.Errorf("got raw=%d desired=%d reason=%s, want raw=%d desired=%d reason=%s",
					d.Raw, d.Desired, d.Reason, tt.wantRaw, tt.wantDesired, tt.wantReason)
			}
			if d.Changed() != (tt.wantDesired != tt.current) {
				t.Error("Changed() inconsistent")
			}
		})
	}
}

func TestMultipleSignalsHighestWins(t *testing.T) {
	sigs := []Signal{
		{Name: "cpu_p50", Current: 30, Target: 60}, // wants 2
		{Name: "cpu_p95", Current: 99, Target: 90}, // wants 5
	}
	d := Calculate(4, sigs, Limits{Min: 1, Max: 10, StepUp: 3, StepDown: 3})
	if d.Raw != 5 || d.Driver != "cpu_p95" || d.Desired != 5 {
		t.Errorf("got %+v", d)
	}
	if len(d.Signals) != 2 || d.Signals[0].Desired != 2 || d.Signals[1].Desired != 5 {
		t.Errorf("per-signal results wrong: %+v", d.Signals)
	}

	// Scale-down only when every signal agrees.
	sigs[1].Current = 40 // wants 2
	d = Calculate(4, sigs, Limits{Min: 1, Max: 10, StepUp: 3, StepDown: 3})
	if d.Desired != 2 {
		t.Errorf("expected scale-down to 2, got %+v", d)
	}
}

func TestCheckBounds(t *testing.T) {
	if d, ok := CheckBounds(0, lim); !ok || d.Desired != 2 || d.Reason != ReasonBelowMin {
		t.Errorf("below min: %+v %v", d, ok)
	}
	if d, ok := CheckBounds(15, lim); !ok || d.Desired != 10 || d.Reason != ReasonAboveMax {
		t.Errorf("above max: %+v %v", d, ok)
	}
	if _, ok := CheckBounds(5, lim); ok {
		t.Error("in bounds should not trigger")
	}
}
