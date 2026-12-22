package sessionapi

import "testing"

func TestCompletedWorkAppliesOnlyToTheSetupItChecked(t *testing.T) {
	done := Setup{SpecVersion: 1, PackageDigest: "sha256:same", ServiceAccess: ServicePrivate}
	for _, tc := range []struct {
		name    string
		current Setup
		applies bool
	}{
		{"same setup", done, true},
		{"new spec version", Setup{2, "sha256:same", ServicePrivate}, false},
		{"new package", Setup{1, "sha256:new", ServicePrivate}, false},
		{"switched access", Setup{1, "sha256:same", ServicePublic}, false},
	} {
		if got := done.StillApplies(tc.current); got != tc.applies {
			t.Errorf("%s: StillApplies = %v, want %v", tc.name, got, tc.applies)
		}
	}
	// Work from before the goal had an access applies to the first one it gets.
	if legacy := (Setup{1, "sha256:same", ""}); !legacy.StillApplies(done) {
		t.Error("work checked before the goal had an access should apply to its first access")
	}
}
