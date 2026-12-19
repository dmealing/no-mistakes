package config

import (
	"fmt"
	"strings"
)

// GatePolicy selects how the daemon treats an approval gate its configured
// auto_fix budget cannot settle (gate_policy). It is global-only.
type GatePolicy string

const (
	// GatePolicyPark parks every such gate for the driving worker. It is the
	// default and preserves the behaviour before gate_policy existed.
	GatePolicyPark GatePolicy = "park"
	// GatePolicySafeAuto lets the daemon run objective auto-fix rounds and
	// complete mechanical leftovers without the driving worker. A finding that
	// needs a human (ask-user, a refusal, a Test failure) still parks.
	GatePolicySafeAuto GatePolicy = "safe_auto"
)

func parseGatePolicy(value string) (GatePolicy, error) {
	switch policy := GatePolicy(strings.TrimSpace(value)); policy {
	case "":
		return GatePolicyPark, nil
	case GatePolicyPark, GatePolicySafeAuto:
		return policy, nil
	default:
		return "", fmt.Errorf("gate_policy must be %q or %q, got %q", GatePolicyPark, GatePolicySafeAuto, value)
	}
}

// SafeAuto reports whether the policy is safe_auto.
func (p GatePolicy) SafeAuto() bool {
	return p == GatePolicySafeAuto
}
