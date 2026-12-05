// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

func renderCheckJSON(w io.Writer, res *checkResult) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

type style int

const (
	plain style = iota
	bold
	dim
	green
	yellow
	red
	cyan
)

var sgr = map[style]string{bold: "1", dim: "2", green: "32", yellow: "33", red: "31", cyan: "36"}

// painter wraps text in ANSI colors when enabled.
type painter bool

func (p painter) paint(s string, st style) string {
	if !p || st == plain || s == "" {
		return s
	}
	return "\x1b[" + sgr[st] + "m" + s + "\x1b[0m"
}

// useColor resolves --color. auto colors only a terminal, and honours
// NO_COLOR (https://no-color.org) and TERM=dumb.
func useColor(mode string, out io.Writer) (painter, error) {
	switch mode {
	case "always":
		return true, nil
	case "never":
		return false, nil
	case "auto":
		f, ok := out.(*os.File)
		if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
			return false, nil
		}
		fi, err := f.Stat()
		return painter(err == nil && fi.Mode()&os.ModeCharDevice != 0), nil
	}
	return false, fmt.Errorf("--color %q: want auto, always or never", mode)
}

type cell struct {
	text  string
	style style
}

// renderTable aligns cells by their visible width. text/tabwriter would count
// the color escapes as width and misalign every colored column.
func renderTable(w io.Writer, p painter, indent string, header []string, rows [][]cell) {
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = utf8.RuneCountInString(h)
	}
	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(c.text))
		}
	}
	line := func(cells []cell) {
		var b strings.Builder
		b.WriteString(indent)
		for i, c := range cells {
			b.WriteString(p.paint(c.text, c.style))
			if i < len(cells)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.text)+2))
			}
		}
		fmt.Fprintln(w, b.String())
	}
	hdr := make([]cell, len(header))
	for i, h := range header {
		hdr[i] = cell{h, bold}
	}
	line(hdr)
	for _, r := range rows {
		line(r)
	}
}

func statusStyle(s status) style {
	switch s {
	case statusOK:
		return green
	case statusWarn:
		return yellow
	case statusFail:
		return red
	default:
		return dim
	}
}

// verdictStyle colors a filesystem: usable, fixable on this disk, or not a
// candidate at all.
func verdictStyle(fs preflight.Filesystem) style {
	switch fs.Verdict {
	case preflight.VerdictUsable:
		return green
	case quota.ReasonNotXFS:
		return dim
	case preflight.VerdictKernelTooOld, preflight.VerdictProbeFailed:
		return red
	default:
		return yellow
	}
}

// renderCheck prints the cluster findings, one summary row per node, then
// each probed node's filesystems with the suggested pool directories.
func renderCheck(w io.Writer, p painter, res *checkResult) {
	var rows [][]cell
	for _, f := range res.Cluster {
		rows = append(rows, []cell{{f.Check, plain}, {string(f.Status), statusStyle(f.Status)}, {f.Detail, plain}})
	}
	renderTable(w, p, "", []string{"CLUSTER CHECK", "RESULT", "DETAIL"}, rows)

	if len(res.Nodes) == 0 {
		fmt.Fprintln(w, "\nNo Linux nodes selected.")
		return
	}

	fmt.Fprintln(w)
	rows = nil
	for _, nr := range res.Nodes {
		usable := "-"
		if nr.Report != nil {
			usable = fmt.Sprint(countUsable(nr))
		}
		rows = append(rows, []cell{
			{nr.Node, plain},
			{orDash(nr.Kernel.Detail), statusStyle(nr.Kernel.Status)},
			{string(nr.Probe.Status), statusStyle(nr.Probe.Status)},
			{usable, plain},
			{probeDetail(nr), plain},
		})
	}
	renderTable(w, p, "", []string{"NODE", "KERNEL", "PROBE", "USABLE FILESYSTEMS", "DETAIL"}, rows)

	for _, nr := range res.Nodes {
		if nr.Report == nil {
			continue
		}
		fmt.Fprintf(w, "\n%s\n", p.paint(nr.Node+":", bold))
		rows = nil
		for _, fs := range nr.Report.Filesystems {
			suggestion := cell{"-", plain}
			if s := fs.Suggestion; s != nil {
				st := yellow
				if s.State == preflight.SuggestionReady {
					st = green
				}
				suggestion = cell{fmt.Sprintf("%s (%s)", s.Path, s.State), st}
			}
			// Sharing only matters on a filesystem that could hold a pool.
			shared := "-"
			if fs.FSType == "xfs" {
				shared = orDash(strings.Join(fs.Holds, ","))
			}
			rows = append(rows, []cell{
				{fs.MountPoint, plain}, {fs.Source, plain}, {fs.FSType, plain},
				{fs.Verdict, verdictStyle(fs)}, {shared, plain}, suggestion,
			})
		}
		renderTable(w, p, "  ", []string{"MOUNT", "SOURCE", "TYPE", "VERDICT", "SHARED WITH", "SUGGESTED POOL"}, rows)

		for _, fs := range nr.Report.Filesystems {
			// Non-XFS remedies would repeat "use XFS" for every other disk.
			if fs.Remedy != "" && fs.FSType == "xfs" {
				fmt.Fprintf(w, "  %s: %s\n", fs.MountPoint, p.paint(fs.Remedy, cyan))
			}
			if s := fs.Suggestion; s != nil && s.Command != "" {
				fmt.Fprintf(w, "  %s: %s\n", s.Path, p.paint(s.Command, cyan))
			}
		}
		for _, pp := range nr.Report.PoolPaths {
			st := red
			if pp.Verdict == preflight.VerdictUsable {
				st = green
			}
			fmt.Fprintf(w, "  pool %s: %s\n", pp.Path, p.paint(pp.Verdict, st))
			if pp.Remedy != "" {
				fmt.Fprintf(w, "    remedy: %s\n", p.paint(pp.Remedy, cyan))
			}
		}
	}
}

func countUsable(nr nodeResult) int {
	n := 0
	for _, fs := range nr.Report.Filesystems {
		if fs.Verdict == preflight.VerdictUsable {
			n++
		}
	}
	return n
}

func probeDetail(nr nodeResult) string {
	if nr.Probe.Status != statusOK {
		return nr.Probe.Detail
	}
	if countUsable(nr) == 0 {
		return "no filesystem can back a pool yet"
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
