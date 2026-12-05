// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"fmt"
	"strconv"
	"strings"
)

// MinKernel is the oldest supported kernel. quotactl_fd(2), which every quota
// call in the agent uses, arrived in Linux 5.14.
const (
	MinKernelMajor = 5
	MinKernelMinor = 14
)

// MinKernel is MinKernelMajor.MinKernelMinor as text.
var MinKernel = fmt.Sprintf("%d.%d", MinKernelMajor, MinKernelMinor)

// KernelSupported parses the major.minor prefix of a release string such as
// "5.14.0-427.el9.x86_64" or "6.8.0-45-generic".
func KernelSupported(release string) (bool, error) {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return false, fmt.Errorf("kernel release %q has no major.minor", release)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false, fmt.Errorf("kernel release %q: %w", release, err)
	}
	// "14-rc3" or "14+" on some builds: keep the leading digits.
	minorDigits := parts[1]
	if i := strings.IndexFunc(minorDigits, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		minorDigits = parts[1][:i]
	}
	minor, err := strconv.Atoi(minorDigits)
	if err != nil {
		return false, fmt.Errorf("kernel release %q: %w", release, err)
	}
	return major > MinKernelMajor || (major == MinKernelMajor && minor >= MinKernelMinor), nil
}
