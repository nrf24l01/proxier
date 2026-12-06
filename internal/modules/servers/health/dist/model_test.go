package dist

import (
	"strings"
	"testing"
)

func validCheck(key, role, scope string) Check {
	return Check{Key: key, Name: key, Enabled: true, SourceID: 1, Scope: scope, Role: role,
		IntervalMS: 60000, TimeoutMS: 8000, MaxAgeMS: 180000, Query: "up",
		ProbeLabels: []string{"probe"}, Condition: Condition{Op: "gte", Value: 1},
		AffectsVerdict: true, Metrics: map[string]Metric{}}
}

// A query template that names a field outside the restricted context is
// refused when the profile is saved, not when a poll runs at 3 a.m.
func TestProfileValidationRefusesBrokenTemplate(t *testing.T) {
	c := validCheck("probe", RolePrimary, ScopeEndpoint)
	c.Query = `up{server={{.Server.Secret}}}`
	in := ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{c}}
	err := in.Validate()
	if err == nil {
		t.Fatal("a template naming a missing field was accepted")
	}
	if !strings.Contains(err.Error(), "probe") {
		t.Fatalf("the error does not name the check: %v", err)
	}
}

// A probe-control check gates the primary checks whose probe tuple it names. If
// its labels match none of them, the gate would silently never fire, so the
// definition is refused.
func TestProfileValidationRequiresProbeControlLabelsToMatch(t *testing.T) {
	primary := validCheck("primary", RolePrimary, ScopeEndpoint)
	primary.ProbeLabels = []string{"probe"}
	control := validCheck("control", RoleProbeControl, ScopeEndpoint)
	control.ProbeLabels = []string{"vantage"}
	in := ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{primary, control}}
	if err := in.Validate(); err == nil {
		t.Fatal("a probe-control check with unrelated labels was accepted")
	}
	control.ProbeLabels = []string{"probe"}
	in.Checks[1] = control
	if err := in.Validate(); err != nil {
		t.Fatalf("matching labels were refused: %v", err)
	}
}

// Probe control is a property of one endpoint's vantage, so a server-scoped one
// would be silently ignored: it is refused instead.
func TestProbeControlMustBeEndpointScoped(t *testing.T) {
	c := validCheck("control", RoleProbeControl, ScopeServer)
	if err := c.Normalize(); err == nil {
		t.Fatal("a server-scoped probe-control check was accepted")
	}
}
