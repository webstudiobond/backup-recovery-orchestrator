package mount

import "testing"

func TestValidateUnitName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		unit    string
		wantErr bool
	}{
		{name: "empty unit is not configured", unit: "", wantErr: false},
		{name: "mount unit", unit: "mnt-offsite.mount", wantErr: false},
		{name: "automount unit", unit: "mnt-offsite.automount", wantErr: false},
		{name: "escaped mount unit", unit: `mnt-off\x2dsite.mount`, wantErr: false},
		{name: "bare suffix", unit: ".mount", wantErr: true},
		{name: "service unit", unit: "mnt-offsite.service", wantErr: true},
		{name: "target unit", unit: "mnt-offsite.target", wantErr: true},
		{name: "unit with path separator", unit: "etc/systemd/system/mnt-offsite.mount", wantErr: true},
		{name: "unit with whitespace", unit: "mnt offsite.mount", wantErr: true},
		{name: "unit with pattern", unit: "*.mount", wantErr: true},
		{name: "unit starting with dash", unit: "-offsite.mount", wantErr: true},
		{name: "unit starting with dot", unit: ".offsite.mount", wantErr: true},
		{name: "unit with double dot", unit: "mnt-off..site.mount", wantErr: true},
		{name: "unit with control character", unit: "mnt-off\x00site.mount", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateUnitName(tc.unit)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateUnitName(%q) error = %v, wantErr = %v", tc.unit, err, tc.wantErr)
			}
		})
	}
}
