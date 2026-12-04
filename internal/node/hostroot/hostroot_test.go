// SPDX-License-Identifier: Apache-2.0

package hostroot

import "testing"

func TestResolve(t *testing.T) {
	cases := []struct {
		name, root, path, want string
	}{
		{"empty root is the host itself", "", "/var/lib/local-volume", "/var/lib/local-volume"},
		{"slash root is the host itself", "/", "/var/lib/local-volume", "/var/lib/local-volume"},
		{"slash root with a trailing slash", "//", "/var/lib/local-volume", "/var/lib/local-volume"},
		{"container root prefixes", "/host", "/var/lib/local-volume", "/host/var/lib/local-volume"},
		{"trailing slash on the root is not doubled", "/host/", "/var/lib/local-volume", "/host/var/lib/local-volume"},
		{"a volume path nests under its pool's", "/host", "/var/lib/local-volume/pvc-1", "/host/var/lib/local-volume/pvc-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Resolve(c.root, c.path); got != c.want {
				t.Errorf("Resolve(%q, %q) = %q, want %q", c.root, c.path, got, c.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	for _, ok := range []string{"", "/", "/host", "/mnt/host/"} {
		if err := Validate(ok); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"host", "./host", "host/"} {
		if err := Validate(bad); err == nil {
			t.Errorf("Validate(%q) accepted a relative root; every resolved path would be relative to the working directory", bad)
		}
	}
}
