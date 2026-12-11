package e2e

import "testing"

// TestUnderPerm runs the family's tests again against a 9ramfs that
// enforces permissions (-perm), as the user that owns everything: the
// clients must not depend on permissions being ignored.
func TestUnderPerm(t *testing.T) {
	ramfsArgs = []string{"-perm"}
	defer func() { ramfsArgs = nil }()
	for _, tc := range []struct {
		name string
		fn   func(*testing.T)
	}{
		{"FsxOverRamfs", TestFsxOverRamfs},
		{"9shCopiesTreeInAndOut", Test9shCopiesTreeInAndOut},
		{"9shRenameAndRemove", Test9shRenameAndRemove},
		{"9vcsThrough9sh", Test9vcsThrough9sh},
		{"9pc", Test9pc},
		{"9shDashC", Test9shDashC},
		{"9edSavesThrough9sh", Test9edSavesThrough9sh},
	} {
		t.Run(tc.name, tc.fn)
	}
}
