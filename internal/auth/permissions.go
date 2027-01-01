package auth

import "slices"

// Permission names one thing a caller may ask Consize to do. The values are
// part of the API contract (components.schemas.Permission).
type Permission string

const (
	PermissionRead                  Permission = "read"
	PermissionRunDiscovery          Permission = "discovery.run"
	PermissionReviewRecommendations Permission = "recommendations.review"
	PermissionRequestChanges        Permission = "changes.request"
	PermissionApproveChanges        Permission = "changes.approve"
	PermissionRecoverChanges        Permission = "changes.recover"
	PermissionManagePolicies        Permission = "policies.manage"
	PermissionManageIntegrations    Permission = "integrations.manage"
	PermissionManageAccess          Permission = "access.manage"
)

var allPermissions = []Permission{
	PermissionRead, PermissionRunDiscovery, PermissionReviewRecommendations,
	PermissionRequestChanges, PermissionApproveChanges, PermissionRecoverChanges,
	PermissionManagePolicies, PermissionManageIntegrations, PermissionManageAccess,
}

// rolePermissions is the only place that says what a role may do. Roles are
// not ranked: an administrator runs Consize and does not, by that alone,
// change infrastructure.
var rolePermissions = map[string][]Permission{
	RoleViewer: {PermissionRead},
	RoleOperator: {
		PermissionRead, PermissionRunDiscovery, PermissionReviewRecommendations,
		PermissionRequestChanges, PermissionRecoverChanges,
	},
	RoleAdmin: {
		PermissionRead, PermissionRunDiscovery, PermissionReviewRecommendations,
		PermissionApproveChanges, PermissionRecoverChanges,
		PermissionManagePolicies, PermissionManageIntegrations, PermissionManageAccess,
	},
}

// Permissions lists every permission, in contract order.
func Permissions() []Permission { return slices.Clone(allPermissions) }

// Valid reports whether p is a known permission.
func (p Permission) Valid() bool { return slices.Contains(allPermissions, p) }

// Permissions returns what the identity may do, in contract order. An unknown
// kind or role may do nothing.
func (i Identity) Permissions() []Permission {
	if i.Kind == KindLocal {
		return Permissions()
	}
	out := []Permission{}
	for _, p := range allPermissions {
		if i.Can(p) {
			out = append(out, p)
		}
	}
	return out
}

// Can reports whether the identity holds p.
func (i Identity) Can(p Permission) bool {
	if !p.Valid() {
		return false
	}
	if i.Kind == KindLocal {
		return true
	}
	if slices.Contains(rolePermissions[i.Role], p) {
		return true
	}
	return p == PermissionApproveChanges && i.CanApprove && grantableApproval(i.Role)
}

// grantableApproval reports whether approval can be added to a role. A viewer
// only reads, and an administrator already approves.
func grantableApproval(role string) bool { return role == RoleOperator }
