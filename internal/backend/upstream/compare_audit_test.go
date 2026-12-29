package upstream

import "testing"

func TestSoftwareNewerThan_BuildMetadataRevisions(t *testing.T) {
	cases := []struct {
		installed string
		candidate string
		want      bool
	}{
		{"2.22.0", "2.22.0+r1", true},
		{"2.22.0+r1", "2.22.0+r2", true},
		{"2.22.0+r2", "2.22.0+r1", false},
		{"2.22.0+r2", "2.22.0+r2", false},
		{"2.22.0+r2", "2.22.1", true},
		{"3.24.2-1", "3.24.2-1+auto1", true},
		{"3.24.2-1+auto1", "3.24.2-1+auto2", true},
		{"3.24.2-1+auto2", "3.24.2-2", true},
	}
	for _, tc := range cases {
		if got := SoftwareNewerThan(tc.installed, tc.candidate); got != tc.want {
			t.Errorf("SoftwareNewerThan(%q, %q) = %t, want %t", tc.installed, tc.candidate, got, tc.want)
		}
	}
}
