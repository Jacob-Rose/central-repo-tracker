package server

import "slices"

// What each role may do beyond their own things. Everything that isn't a
// user's own work is behind one of these, so this file is the whole list. A
// page or action checks a permission, never a role; any number of users can
// have either role.

type Permission string

const (
	PermEveryone Permission = "everyone" // others' devices, copies, forge accounts, attention items
	PermRepos    Permission = "repos"
	PermForges   Permission = "forges"
	PermUsers    Permission = "users"
	PermServer   Permission = "server"
)

// permissions lists them with what they allow, as /admin shows it.
var permissions = []struct {
	Perm Permission
	What string
}{
	{PermEveryone, "See and manage everyone's devices, copies, forge accounts and attention items"},
	{PermRepos, "Decide which repos are the organization's, answer requests for it, rename and archive shared repos"},
	{PermForges, "Add forge accounts for everyone, and other names for forges"},
	{PermUsers, "Add, rename, disable and delete users, change roles, reset passwords, read the audit log"},
	{PermServer, "Change server settings, read the server's log, export the database"},
}

var rolePermissions = map[string][]Permission{
	RoleAdmin:  {PermEveryone, PermRepos, PermForges, PermUsers, PermServer},
	RoleMember: {},
}

// Can reports whether the user's role has the permission.
func (u *User) Can(p Permission) bool {
	return u != nil && slices.Contains(rolePermissions[u.Role], p)
}

type permissionRow struct {
	What          string
	Admin, Member bool
}

func permissionTable() []permissionRow {
	var out []permissionRow
	for _, p := range permissions {
		out = append(out, permissionRow{p.What, slices.Contains(rolePermissions[RoleAdmin], p.Perm), slices.Contains(rolePermissions[RoleMember], p.Perm)})
	}
	return out
}
