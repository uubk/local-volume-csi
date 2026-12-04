// SPDX-License-Identifier: Apache-2.0

// Package enforcement holds the single evaluator that decides whether an
// adopted volume may move from Account to Enforce, and the operator
// intent that governs it.
package enforcement

import "fmt"

// Label carries the operator's intent for one volume's transition.
const Label = "localvolume.k8s.maxf.dev/enforcement"

// Policy is the operator's declared intent.
type Policy string

const (
	// PolicyReject is the default and is what happens when nothing is
	// set. It is accepted as an explicit value too, so a bulk script can
	// label every volume in a selection uniformly.
	PolicyReject Policy = "Reject"

	// PolicyGrowToActual asks the controller to raise the request to
	// cover observed usage FIRST. It never touches quotaMode: under
	// the grow is a prior action, so there is no window in
	// which the object says Enforce while the request is still too
	// small.
	PolicyGrowToActual Policy = "GrowToActual"

	// PolicyForce applies the limit regardless. Documented as
	// data-affecting. It is the one value both the admission
	// guard and the node agent honour.
	PolicyForce Policy = "Force"
)

// PolicyFor reads the intent off an object's labels.
func PolicyFor(labels map[string]string) (Policy, error) {
	value, present := labels[Label]
	if !present || value == "" {
		return PolicyReject, nil
	}
	switch Policy(value) {
	case PolicyReject, PolicyGrowToActual, PolicyForce:
		return Policy(value), nil
	}
	return "", fmt.Errorf(
		"%s=%q is not a recognised enforcement policy: use %q, %q or %q "+
			"(values are case-sensitive)",
		Label, value, PolicyReject, PolicyGrowToActual, PolicyForce)
}

// Forced reports whether an object carries the Force override. It
// swallows the unrecognised-value error deliberately: a caller asking
// only "is this forced" must read an unparseable label as NOT forced,
// which is the safe direction.
func Forced(labels map[string]string) bool {
	policy, err := PolicyFor(labels)
	return err == nil && policy == PolicyForce
}
