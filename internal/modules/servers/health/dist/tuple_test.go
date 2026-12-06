package dist

import (
	"strings"
	"testing"
)

// Two primary checks that share a probe-label tuple are one vote: that is the
// HA-replica shape and it must keep working. Two checks that ask *different*
// questions about one vantage under the same tuple, however, can only ever
// disagree into an unresolved probe, so the profile is refused when it is
// saved instead of silently deciding nothing at 3 a.m.
func TestProfileValidationRefusesDifferentPrimaryQuestionsOnOneTuple(t *testing.T) {
	a := validCheck("reach", RolePrimary, ScopeEndpoint)
	a.Query = "probe_success"
	b := validCheck("payload", RolePrimary, ScopeEndpoint)
	b.Query = "probe_payload_ok"
	in := ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{a, b}}
	err := in.Validate()
	if err == nil {
		t.Fatal("two different primary questions on one probe tuple were accepted")
	}
	if !strings.Contains(err.Error(), "probe") {
		t.Fatalf("the error does not explain the tuple: %v", err)
	}

	// A different condition is a different question too.
	c := validCheck("payload", RolePrimary, ScopeEndpoint)
	c.Query = a.Query
	c.Condition = Condition{Op: "gt", Value: 0}
	in = ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{a, c}}
	if err := in.Validate(); err == nil {
		t.Fatal("two different primary conditions on one probe tuple were accepted")
	}

	// The same question from two sources is the HA shape: one vote, allowed.
	d := validCheck("reach-2", RolePrimary, ScopeEndpoint)
	d.SourceID = 2
	d.Query = a.Query
	in = ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{a, d}}
	if err := in.Validate(); err != nil {
		t.Fatalf("an HA replica pair was refused: %v", err)
	}

	// Asking the second question under its own tuple is the documented fix.
	e := validCheck("payload", RolePrimary, ScopeEndpoint)
	e.Query = "probe_payload_ok"
	e.ProbeLabels = []string{"probe", "check"}
	in = ProfileInput{Key: "p", Type: "distributed", Policy: DefaultPolicy(), Checks: []Check{a, e}}
	if err := in.Validate(); err != nil {
		t.Fatalf("a distinct probe tuple was refused: %v", err)
	}
}
