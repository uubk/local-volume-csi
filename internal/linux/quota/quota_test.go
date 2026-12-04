// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"runtime"
	"testing"
)

func TestSupportedReportsPlatform(t *testing.T) {
	err := Supported()
	if runtime.GOOS == "linux" && err != nil {
		t.Errorf("Supported() = %v on Linux, want nil", err)
	}
	if runtime.GOOS != "linux" && err == nil {
		t.Error("Supported() should report an error off Linux")
	}
}
