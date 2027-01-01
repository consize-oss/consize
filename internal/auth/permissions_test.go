package auth

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestRolesAreNotRanked(t *testing.T) {
	admin := Identity{Role: RoleAdmin, Kind: KindToken}
	operator := Identity{Role: RoleOperator, Kind: KindToken}
	if admin.Can(PermissionRequestChanges) {
		t.Error("an administrator must not change infrastructure without the operator role")
	}
	if !admin.Can(PermissionApproveChanges) || operator.Can(PermissionApproveChanges) {
		t.Error("approval belongs to administrators and to operators who were granted it")
	}
	operator.CanApprove = true
	if !operator.Can(PermissionApproveChanges) || operator.Can(PermissionManageAccess) {
		t.Error("the approval grant must add approval and nothing else")
	}
}

func TestUnknownIdentitiesHoldNothing(t *testing.T) {
	for _, identity := range []Identity{{}, {Role: "owner", Kind: KindToken}, {Role: "ADMIN", Kind: KindToken}, {Role: "owner", CanApprove: true}, {Role: RoleViewer, CanApprove: true}} {
		want := 0
		if identity.Role == RoleViewer {
			want = 1
		}
		if got := identity.Permissions(); len(got) != want {
			t.Errorf("%+v holds %v", identity, got)
		}
	}
	if (Identity{Kind: KindLocal}).Can("changes.everything") {
		t.Error("an unknown permission was granted")
	}
}

func TestLocalModeHoldsEveryPermission(t *testing.T) {
	a, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := a.Authenticate(nil)
	if err != nil || !slices.Equal(identity.Permissions(), Permissions()) {
		t.Fatalf("%+v %v", identity, err)
	}
}

func TestApprovalGrantNeedsAnOperator(t *testing.T) {
	t.Setenv("CONSIZE_TEST_TOKEN", "this-is-a-long-test-token-value")
	for role, ok := range map[string]bool{RoleViewer: false, RoleOperator: true, RoleAdmin: true} {
		_, err := New(Config{Enabled: true, Tokens: []TokenConfig{{Subject: "a", Role: role, TokenEnv: "CONSIZE_TEST_TOKEN", CanApprove: true}}})
		if (err == nil) != ok {
			t.Errorf("%s: %v", role, err)
		}
	}
}

// The published matrix is what administrators assign roles from.
func TestAccessReferenceMatchesRoles(t *testing.T) {
	raw, err := os.ReadFile("../../docs/reference/access.md")
	if err != nil {
		t.Fatal(err)
	}
	documented := map[string][]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		cells := strings.Split(strings.Trim(line, "| "), "|")
		if len(cells) != 5 || !strings.Contains(cells[0], "`") {
			continue
		}
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		documented[strings.Trim(cells[0], "`")] = cells[2:]
	}
	if len(documented) != len(Permissions()) {
		t.Fatalf("access.md lists %d permissions, the code has %d", len(documented), len(Permissions()))
	}
	for _, p := range Permissions() {
		for i, role := range []string{RoleViewer, RoleOperator, RoleAdmin} {
			want := "No"
			if (Identity{Role: role}).Can(p) {
				want = "Yes"
			} else if (Identity{Role: role, CanApprove: true}).Can(p) {
				want = "If granted"
			}
			if cells := documented[string(p)]; len(cells) != 3 || cells[i] != want {
				t.Errorf("%s for %s: documented %v, code says %s", p, role, cells, want)
			}
		}
	}
}
