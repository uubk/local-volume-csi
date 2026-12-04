// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"sort"
	"text/tabwriter"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// byteUsageCaveat is printed verbatim after every `adoptable` table. Before adoption
// there is no project ID and so no quota accounting, so measuring a legacy volume's
// real size would mean a du-style tree walk per volume across production nodes
// during the migration window. Silence here would read as "zero".
const byteUsageCaveat = `Byte usage is deliberately not reported here. Before adoption a volume has no
project ID and therefore no quota accounting, so the only way to measure it
would be to walk every tree -- which this design removed on purpose. Adopt
into Account mode, then run ` + "`lv-preflight status`" + `, where the kernel reports
usage live and for free.
`

// adoptionState is the ADOPTION column: where this PV sits relative to the annotation
// pair, independently of what Evaluate thinks of it. "Would adoption work" is
// Evaluate's question; "has anyone asked for it yet" is this one.
type adoptionState string

const (
	// stateNotRequested is a legacy PV carrying neither annotation, which is the row
	// `adoptable` exists for -- see buildAdoptableRows.
	stateNotRequested adoptionState = "not-requested"

	// stateRequested is adopt=true with no adopted-at yet: either the
	// reconciler has not got to it, or it refused.
	stateRequested adoptionState = "requested"

	// stateAdopted is adopted-at present. The reconciler is finished
	// with this PV and will never act on it again.
	stateAdopted adoptionState = "adopted"
)

// adoptableRow is one rendered row of `lv-preflight adoptable`.
// Adoptable is true iff Refusal is empty -- the same convention
// adoption.Verdict itself uses.
type adoptableRow struct {
	PV        string
	Node      string
	Pool      string
	Path      string
	State     adoptionState
	Adoptable bool
	Refusal   adoption.Refusal
	Message   string

	// NodeID and InodeRating are populated only when the row is adoptable AND not
	// already adopted: a hypothetical future rating is meaningless for a volume that
	// already has a real one recorded on its LocalVolume.
	NodeID      string
	InodeRating int64

	// AlreadyAdopted is presence of the adopted-at annotation; AdoptedAt is its value,
	// which may be empty while AlreadyAdopted still reads true. Populated regardless of
	// what Evaluate says, because the reconciler skips an already-adopted PV
	// unconditionally — so a re-evaluated verdict describes an attempt never made.
	AlreadyAdopted bool
	AdoptedAt      string

	// Labels are the PV's own, for filterAdoptableRowsBySelector.
	Labels map[string]string
}

// buildAdoptableRows decides nothing about adoptability itself: it takes the same
// inputs adoption.Evaluate takes and returns rendered rows, so the table is testable
// against fixture slices with no cluster. pvs must be every PersistentVolume in the
// cluster, not the ones an operator asked about: whether one is adoptable depends on
// the others.
func buildAdoptableRows(
	pvs []corev1.PersistentVolume,
	nodes []corev1.Node,
	pools []v1alpha1.LocalVolumePool,
	nodeStatus map[string]*v1alpha1.LocalVolumeNode,
	volumes []v1alpha1.LocalVolume,
) []adoptableRow {
	var rows []adoptableRow
	for i := range pvs {
		pv := &pvs[i]

		verdict := adoption.Evaluate(pv, nodes, pools, nodeStatus, pvs, volumes)
		if verdict.Refusal == adoption.RefusalNotALocalVolume {
			continue
		}

		row := adoptableRow{
			PV:        pv.Name,
			Node:      verdict.NodeName,
			Path:      verdict.Path,
			State:     stateFor(pv),
			Adoptable: verdict.Adoptable,
			Refusal:   verdict.Refusal,
			Message:   verdict.Message,
			Labels:    pv.Labels,
		}
		// Verdict.Pool is populated only from the containment step
		// onward: unset on the first
		// three refusal classes. Tolerate that rather than
		// dereferencing a nil pointer.
		if verdict.Pool != nil {
			row.Pool = verdict.Pool.Name
		}

		row.AlreadyAdopted = adoption.AlreadyAdopted(pv)
		switch {
		case row.AlreadyAdopted:
			row.AdoptedAt = pv.Annotations[adoption.AnnotationAdoptedAt]
		case verdict.Adoptable:
			row.NodeID = verdict.NodeID
			if ns := nodeStatus[verdict.NodeName]; ns != nil {
				row.InodeRating = inodeRatingFor(pv, verdict.Pool, ns)
			}
		}

		rows = append(rows, row)
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].PV < rows[j].PV })
	return rows
}

// filterAdoptableRowsBySelector narrows `adoptable`'s rows to the PersistentVolumes a
// label selector matches. It filters rows rather than the List, because a volume
// outside the selection can still be the reason one inside it is refused.
func filterAdoptableRowsBySelector(rows []adoptableRow, selector labels.Selector) []adoptableRow {
	var filtered []adoptableRow
	for _, r := range rows {
		if selector.Matches(labels.Set(r.Labels)) {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// filterAdoptableRowsByNode narrows `adoptable`'s rows to the one resolved node an
// operator names: this subcommand evaluates every PV in the cluster, so on a cluster
// carrying unrelated local PVs the table fills with rows for volumes nobody asked
// about.
func filterAdoptableRowsByNode(rows []adoptableRow, node string) []adoptableRow {
	if node == "" {
		return rows
	}
	var filtered []adoptableRow
	for _, r := range rows {
		if r.Node == node {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// stateFor reads the annotation pair, and only the annotation pair. AlreadyAdopted is
// checked first because the reconciler never removes the adopt annotation: an adopted
// PV satisfies Requested forever, so testing Requested first would report every
// finished volume as merely requested.
func stateFor(pv *corev1.PersistentVolume) adoptionState {
	switch {
	case adoption.AlreadyAdopted(pv):
		return stateAdopted
	case adoption.Requested(pv):
		return stateRequested
	default:
		return stateNotRequested
	}
}

// inodeRatingFor computes the inode rating an adoptable PV WOULD receive if adopted
// now, using the same quota.DeriveInodeLimit the node agent calls at create time, so
// this report can never diverge from what provisioning would produce.
func inodeRatingFor(
	pv *corev1.PersistentVolume, pool *v1alpha1.LocalVolumePool, ns *v1alpha1.LocalVolumeNode,
) int64 {
	var perGiB int64
	for _, ps := range ns.Status.Pools {
		if ps.Name == pool.Name {
			perGiB = ps.EffectiveInodeLimitPerGiB
			break
		}
	}
	return int64(quota.DeriveInodeLimit(
		uint64(pv.Spec.Capacity.Storage().Value()),
		uint64(perGiB),
		uint64(pool.Spec.MinInodesPerVolume),
	))
}

// renderAdoptable prints the `adoptable` table and, always, the no-bytes explanation.
// There is no code path that produces this table without also producing that sentence.
func renderAdoptable(w io.Writer, rows []adoptableRow) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PV\tNODE\tPOOL\tPATH\tADOPTION\tVERDICT")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			r.PV, dash(r.Node), dash(r.Pool), dash(r.Path), r.State, verdictText(r))
	}
	tw.Flush() //nolint:errcheck // writing to os.Stdout; nothing to recover from here

	fmt.Fprintln(w)
	fmt.Fprint(w, byteUsageCaveat)
}

// verdictText renders one row's VERDICT cell: "Adopted <timestamp>" for a PV already
// carrying the annotation, otherwise the adoptable summary or the refusal's own
// message, never re-derived.
func verdictText(r adoptableRow) string {
	switch {
	case r.AlreadyAdopted:
		if r.AdoptedAt == "" {
			return "Adopted"
		}
		return fmt.Sprintf("Adopted %s", r.AdoptedAt)
	case r.Adoptable:
		return fmt.Sprintf("Adoptable (nodeID %s, inode rating %d)", r.NodeID, r.InodeRating)
	default:
		return fmt.Sprintf("%s: %s", r.Refusal, r.Message)
	}
}

// dash renders an unpopulated Verdict field as "-" rather than an empty, easy-to-
// misread table cell — and never as Go's "<nil>", which a bare %v on a nil pointer
// would print.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// statusRow is one rendered row of `lv-preflight status`. The
// transition verdict lives HERE, as extra columns on the after-adoption
// view, rather than as a new subcommand -- see main.go's package doc for
// the reasoning and its counter-argument.
type statusRow struct {
	Name      string
	Mode      string
	Phase     string
	UsedBytes int64
	Requested int64
	Inodes    int64

	// Refusal and the two shortfalls come from enforcement.Evaluate, the SAME function
	// the admission guard and the node agent's invariant call. A locally reimplemented
	// "exceeds" test is how an operator is told "this will be admitted" and then watches
	// the guard refuse it moments later.
	Refusal         enforcement.Refusal
	ShortfallBytes  int64
	ShortfallInodes int64

	// GrowToActual predicts internal/controller/grow's own StorageClass gate for this
	// volume right now. Populated only when Refusal names an exceeds-refusal AND the
	// volume is still in Account mode, since that reconciler does not read the PVC on
	// any other verdict or mode.
	GrowToActual string
}

// statusVerdictText renders one status row's transition verdict as a word an operator
// cannot misread as a pass: RefusalUsageNotFinal and RefusalUsageUnknown both render
// under "Indeterminate", with no path from either to "Allowed". The rest restate
// enforcement's own vocabulary rather than paraphrasing it, so a value here can be
// grepped straight back to the package that decided it.
func statusVerdictText(refusal enforcement.Refusal) string {
	switch refusal {
	case enforcement.RefusalNone:
		return "Allowed"
	case enforcement.RefusalUsageNotFinal, enforcement.RefusalUsageUnknown:
		return fmt.Sprintf("Indeterminate (%s)", refusal)
	default:
		return string(refusal)
	}
}

// growToActualStorageClassVerdict predicts what internal/controller/grow's
// StorageClass gate would say about this volume right now, mirroring its precondition
// and lookup exactly — same branches, same order — so the prediction cannot diverge.
func growToActualStorageClassVerdict(
	volume *v1alpha1.LocalVolume,
	pvcs map[string]*corev1.PersistentVolumeClaim, pvcsAvailable bool,
	classes map[string]*storagev1.StorageClass, classesAvailable bool,
) string {
	if volume.Spec.Claim == nil {
		return "OK (no PersistentVolumeClaim to check)"
	}
	if !pvcsAvailable {
		return "Unknown (PersistentVolumeClaims could not be listed -- check RBAC)"
	}

	key := volume.Spec.Claim.Namespace + "/" + volume.Spec.Claim.Name
	pvc, found := pvcs[key]
	if !found {
		return fmt.Sprintf("OK (PersistentVolumeClaim %s gone; nothing to check)", key)
	}

	className := ""
	if pvc.Spec.StorageClassName != nil {
		className = *pvc.Spec.StorageClassName
	}
	if className == "" {
		return fmt.Sprintf("Refused (PersistentVolumeClaim %s has no storageClassName)", key)
	}
	if !classesAvailable {
		return "Unknown (StorageClasses could not be listed -- check RBAC)"
	}

	sc, found := classes[className]
	switch {
	case !found:
		// Mirrors reconcilePVC's own IsNotFound branch on the
		// StorageClass Get: absence reads exactly like
		// allowVolumeExpansion=false, not as unresolved.
		return fmt.Sprintf("Refused (StorageClass %q not found)", className)
	case sc.AllowVolumeExpansion == nil || !*sc.AllowVolumeExpansion:
		return fmt.Sprintf("Refused (StorageClass %q does not allow expansion)", className)
	default:
		return "OK"
	}
}

// buildStatusRows reports usage AFTER adoption, read straight from each LocalVolume's
// spec and status — no walk. Only Adopted volumes are included, matching the
// population `adoptable` predicts for.
func buildStatusRows(
	volumes []v1alpha1.LocalVolume,
	pvcs map[string]*corev1.PersistentVolumeClaim, pvcsAvailable bool,
	classes map[string]*storagev1.StorageClass, classesAvailable bool,
) []statusRow {
	var rows []statusRow
	for i := range volumes {
		lv := &volumes[i]
		if lv.Spec.Provenance != v1alpha1.ProvenanceAdopted {
			continue
		}

		verdict := enforcement.Evaluate(enforcement.UsageFromStatus(lv), enforcement.LimitsFor(lv))

		row := statusRow{
			Name:            lv.Name,
			Mode:            string(lv.Spec.QuotaMode),
			Phase:           string(lv.Status.Phase),
			UsedBytes:       lv.Status.UsedBytes,
			Requested:       lv.Spec.RequestedBytes,
			Inodes:          lv.Status.InodesUsed,
			Refusal:         verdict.Refusal,
			ShortfallBytes:  verdict.ShortfallBytes,
			ShortfallInodes: verdict.ShortfallInodes,
		}

		exceeds := verdict.Refusal == enforcement.RefusalUsageExceedsRequest ||
			verdict.Refusal == enforcement.RefusalUsageExceedsInodeRating
		if exceeds && lv.Spec.QuotaMode == v1alpha1.QuotaModeAccount {
			row.GrowToActual = growToActualStorageClassVerdict(lv, pvcs, pvcsAvailable, classes, classesAvailable)
		}

		rows = append(rows, row)
	}

	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	return rows
}

// renderStatus prints usage and the transition verdict in the same table.
func renderStatus(w io.Writer, rows []statusRow) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMODE\tPHASE\tUSED\tREQUESTED\tINODES\tVERDICT\tSHORTFALL_BYTES\tSHORTFALL_INODES\tGROWTOACTUAL")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%s\t%d\t%d\t%s\n",
			r.Name, r.Mode, r.Phase, r.UsedBytes, r.Requested, r.Inodes,
			statusVerdictText(r.Refusal), r.ShortfallBytes, r.ShortfallInodes, dash(r.GrowToActual))
	}
	tw.Flush() //nolint:errcheck // writing to os.Stdout; nothing to recover from here
}

// consumerRow is one row of `lv-preflight consumers`: the same ranking
// exhaustion.RankConsumers puts in the
// PoolNearFull event, on demand, because the event ages out.
type consumerRow struct {
	Node, Pool, Name, Phase, Claim string
	UsedBytes                      int64
	Reclaim, Provenance            string
}

// buildConsumerRows ranks every (node, pool) in scope. Volumes are matched to a node
// by LocalVolumeNode.status.nodeID — the identity the agent resolved — never by the
// object's name. pvs is best-effort: when it was Forbidden, RECLAIM reads a distinct
// Unknown token rather than "unknown", which means the PV is genuinely absent.
func buildConsumerRows(
	nodes []v1alpha1.LocalVolumeNode, volumes []v1alpha1.LocalVolume,
	pvs map[string]*corev1.PersistentVolume, pvsAvailable bool, node, pool string,
) ([]consumerRow, map[string]exhaustion.Report) {
	var rows []consumerRow
	reports := map[string]exhaustion.Report{}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	for i := range nodes {
		lvn := &nodes[i]
		if node != "" && lvn.Name != node {
			continue
		}
		poolNames := make([]string, 0, len(lvn.Status.Pools))
		for _, p := range lvn.Status.Pools {
			if pool == "" || p.Name == pool {
				poolNames = append(poolNames, p.Name)
			}
		}
		sort.Strings(poolNames)
		for _, poolName := range poolNames {
			var mine []*v1alpha1.LocalVolume
			for j := range volumes {
				lv := &volumes[j]
				if lv.Spec.NodeID == lvn.Status.NodeID && lv.Spec.PoolName == poolName {
					mine = append(mine, lv)
				}
			}
			report := exhaustion.RankConsumers(mine, pvs, len(mine))
			reports[lvn.Name+"/"+poolName] = report
			for _, c := range report.Consumers {
				reclaim := c.ReclaimPolicy
				if !pvsAvailable {
					reclaim = "Unknown (PersistentVolumes not readable)"
				}
				rows = append(rows, consumerRow{Node: lvn.Name, Pool: poolName, Name: c.Name, Phase: string(c.Phase),
					Claim: c.Claim, UsedBytes: c.UsedBytes, Reclaim: reclaim, Provenance: string(c.Provenance)})
			}
		}
	}
	return rows, reports
}

// renderConsumers prints the table and one total line per (node, pool).
func renderConsumers(w io.Writer, rows []consumerRow, reports map[string]exhaustion.Report) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tPOOL\tNAME\tPHASE\tCLAIM\tUSED\tRECLAIM\tPROVENANCE")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", r.Node, r.Pool, r.Name, r.Phase, r.Claim, r.UsedBytes, r.Reclaim, r.Provenance)
	}
	tw.Flush() //nolint:errcheck // writing to os.Stdout; nothing to recover from here
	keys := make([]string, 0, len(reports))
	for k := range reports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := reports[k]
		plural := "s"
		if r.RetainedCount == 1 {
			plural = ""
		}
		fmt.Fprintf(w, "%s: %d held by %d retained volume%s\n", k, r.RetainedBytes, r.RetainedCount, plural)
	}
}
