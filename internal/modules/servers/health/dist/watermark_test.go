package dist

import (
	"testing"
	"time"
)

// The confirmation watermark follows decisive primary measurements, not a
// refreshed control (reference) series: a new control sample alone must not
// advance a confirmation round.
func TestWatermarkFollowsPrimaryNotControl(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	p := DefaultPolicy()
	primary := check(1, RolePrimary, ScopeEndpoint)
	control := check(2, RoleReference, ScopeEndpoint)
	first := evalInput(t0, p, []Check{primary, control}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, t0),
		obs(t, 1, 2, "main", "de", RoleReference, Pass, t0),
	})
	r1 := Evaluate(first)
	if r1.Candidate != Blocked || !r1.Decisive {
		t.Fatalf("first: %+v", r1)
	}
	// A minute later only the control series is new; the primary failure sample
	// is the same measurement.
	second := evalInput(t0.Add(time.Minute), p, []Check{primary, control}, []string{"main"}, []Observation{
		obs(t, 1, 1, "main", "ru", RolePrimary, Fail, t0),
		obs(t, 1, 2, "main", "de", RoleReference, Pass, t0.Add(time.Minute)),
	})
	r2 := Evaluate(second)
	if r2.Candidate != Blocked {
		t.Fatalf("second: %+v", r2)
	}
	if r2.Watermark.After(r1.Watermark) {
		t.Fatalf("a refreshed control series advanced the confirmation watermark: %v -> %v",
			r1.Watermark, r2.Watermark)
	}
}
