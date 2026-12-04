// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func poolWithHighWater(name string, high int32) v1alpha1.LocalVolumePool {
	pool := testPool(name, nil, "")
	pool.Spec.Exhaustion = &v1alpha1.ExhaustionPolicy{HighWaterPercent: high, LowWaterPercent: high - 10}
	return pool
}

func statusAtPercent(name string, blocks, inodes int64) v1alpha1.PoolStatus {
	const total = 8 << 30
	// used is rounded UP (not total*blocks/100, which rounds down) so
	// that exhaustion.PoolFullness's percentOf -- itself a floor -- reads
	// back exactly `blocks` instead of one point under it. Two floors in
	// a row lose a whole point for any blocks value that does not divide
	// evenly into total (e.g.
	used := (total*blocks + 99) / 100
	return v1alpha1.PoolStatus{Name: name, FilesystemID: "0x801",
		TotalBytes: total, FilesystemAvailBytes: total - used,
		InodesTotal: 1000, InodesFree: 1000 - inodes*10}
}

func TestCapacityCriticalCondition(t *testing.T) {
	cases := []struct {
		name       string
		pools      []v1alpha1.LocalVolumePool
		statuses   []v1alpha1.PoolStatus
		wantStatus metav1.ConditionStatus
		wantReason string
		wantInMsg  string
		catches    string
	}{
		{
			name: "below high water on both axes", pools: []v1alpha1.LocalVolumePool{poolWithHighWater("default", 95)},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("default", 94, 10)},
			wantStatus: metav1.ConditionFalse, wantReason: ReasonBelowHighWater,
			catches: ">= written as >, or the CRD default (95) used instead of the pool's own mark",
		},
		{
			name: "at high water on blocks", pools: []v1alpha1.LocalVolumePool{poolWithHighWater("default", 95)},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("default", 95, 10)},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonAboveHighWater, wantInMsg: `pool "default" at 95% (blocks)`,
			catches: "not naming the axis",
		},
		{
			name: "at high water on inodes with blocks to spare", pools: []v1alpha1.LocalVolumePool{poolWithHighWater("default", 95)},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("default", 10, 97)},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonAboveHighWater, wantInMsg: "(inodes)",
			catches: "evaluating blocks only",
		},
		{
			name: "the pool's OWN mark, not the default", pools: []v1alpha1.LocalVolumePool{poolWithHighWater("default", 80)},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("default", 85, 10)},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonAboveHighWater,
			catches: "hard-coding 95",
		},
		{
			name: "a nil exhaustion block reads the default 95", pools: []v1alpha1.LocalVolumePool{testPool("default", nil, "")},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("default", 96, 10)},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonAboveHighWater,
			catches: "a nil dereference on the pool every unit fixture in this package builds",
		},
		{
			name:       "a faulted pool is skipped, a healthy sibling decides",
			pools:      []v1alpha1.LocalVolumePool{poolWithHighWater("a", 95), poolWithHighWater("b", 95)},
			statuses:   []v1alpha1.PoolStatus{{Name: "a"}, statusAtPercent("b", 50, 10)},
			wantStatus: metav1.ConditionFalse, wantReason: ReasonBelowHighWater,
			catches: "0/0 on the faulted pool read as 100% (or a panic)",
		},
		{
			name: "two pools over: both named", pools: []v1alpha1.LocalVolumePool{poolWithHighWater("a", 95), poolWithHighWater("b", 95)},
			statuses:   []v1alpha1.PoolStatus{statusAtPercent("a", 96, 10), statusAtPercent("b", 99, 10)},
			wantStatus: metav1.ConditionTrue, wantReason: ReasonAboveHighWater, wantInMsg: `pool "b" at 99%`,
			catches: "stopping at the first pool over",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := capacityCriticalCondition(tc.pools, tc.statuses)
			if got.Type != ConditionCapacityCritical || got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("condition = %+v, want %s/%s (catches: %s)", got, tc.wantStatus, tc.wantReason, tc.catches)
			}
			if tc.wantInMsg != "" && !strings.Contains(got.Message, tc.wantInMsg) {
				t.Errorf("message %q lacks %q (catches: %s)", got.Message, tc.wantInMsg, tc.catches)
			}
		})
	}
	unknown := capacityCriticalConditionUnknown()
	if unknown.Type != ConditionCapacityCritical || unknown.Status != metav1.ConditionUnknown || unknown.Reason != ReasonNotEvaluated {
		t.Errorf("unknown = %+v", unknown)
	}
}
