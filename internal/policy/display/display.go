// SPDX-License-Identifier: Apache-2.0

// Package display formats byte counts and fractions for kubectl printer
// columns and event messages, which cannot format numbers themselves.
package display

import "fmt"

// Bytes renders a byte count in binary units, with one decimal when the
// value is not a whole number of that unit.
func Bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d", n)
	}
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi"}
	value := float64(n)
	i := -1
	for value >= unit && i < len(units)-1 {
		value /= unit
		i++
	}
	if value == float64(int64(value)) {
		return fmt.Sprintf("%d%s", int64(value), units[i])
	}
	return fmt.Sprintf("%.1f%s", value, units[i])
}

// Percent is part/whole as a whole percentage, rounded down so that only a
// full volume reads 100%. It is empty when whole is not positive.
func Percent(part, whole int64) string {
	if whole <= 0 {
		return ""
	}
	return fmt.Sprintf("%d%%", part*100/whole)
}

// BytesOf renders used bytes followed by their share of total, such as
// "74.1Mi (3%)". The share is left out when total is not positive.
func BytesOf(used, total int64) string {
	return withPercent(Bytes(used), used, total)
}

// CountOf is BytesOf for plain counts such as inodes.
func CountOf(used, total int64) string {
	return withPercent(fmt.Sprintf("%d", used), used, total)
}

func withPercent(value string, used, total int64) string {
	if p := Percent(used, total); p != "" {
		return value + " (" + p + ")"
	}
	return value
}
