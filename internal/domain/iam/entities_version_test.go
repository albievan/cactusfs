package iam

import (
	"testing"
	"time"
)

// TestVersionsChangeWithWhatIsStored (PLAN Goal AA): every field an edit
// could undo changes the version; the password hash does not.
func TestVersionsChangeWithWhatIsStored(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	base := User{Name: "alice", Groups: []string{"ops"}, Roles: []string{"read-only"}, Policies: []string{"p"}, Email: "a@example.com", CreatedAt: at}
	for _, c := range []struct {
		name   string
		change func(*User)
		same   bool
	}{
		{name: "nothing", change: func(*User) {}, same: true},
		{name: "the password", change: func(u *User) { u.PasswordHash = "other" }, same: true},
		{name: "the time zone of the same instant", change: func(u *User) { u.CreatedAt = at.In(time.FixedZone("x", 3600)) }, same: true},
		{name: "a group", change: func(u *User) { u.Groups = nil }},
		{name: "a role", change: func(u *User) { u.Roles = append(u.Roles, "auditor") }},
		{name: "a policy", change: func(u *User) { u.Policies = []string{"q"} }},
		{name: "the status", change: func(u *User) { u.Disabled = true }},
		{name: "the address", change: func(u *User) { u.Email = "" }},
		{name: "a role moved to a policy", change: func(u *User) { u.Roles, u.Policies = nil, []string{"read-only", "p"} }},
		{name: "two names made one", change: func(u *User) { u.Groups = []string{"op", "s"} }},
	} {
		changed := base
		changed.Groups, changed.Roles, changed.Policies = append([]string(nil), base.Groups...), append([]string(nil), base.Roles...), append([]string(nil), base.Policies...)
		c.change(&changed)
		if same := changed.Version() == base.Version(); same != c.same {
			t.Errorf("%s: same version = %v, want %v", c.name, same, c.same)
		}
	}
	g := Group{Name: "ops", Roles: []string{"a"}, CreatedAt: at}
	if g.Version() == (Group{Name: "ops", Roles: []string{"b"}, CreatedAt: at}).Version() || g.Version() == (User{Name: "ops", CreatedAt: at}).Version() {
		t.Error("a group's version does not change with its roles, or is a user's")
	}
}

// TestVersionsArePinned: a version decides, in the state machine, whether
// an entry of schema 7 changes a user or a group, so every release must
// compute it the same way (ADR-0037): the hash and the fields it covers are
// part of the entry schema, and a change of either is a new schema.
func TestVersionsArePinned(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 123456789, time.UTC)
	for _, c := range []struct {
		name string
		got  string
		want string
	}{
		{"a user with everything", User{Name: "alice", Groups: []string{"ops"}, Roles: []string{"read-only"}, Policies: []string{"p"}, Disabled: true, Email: "a@example.com", PasswordHash: "h", CreatedAt: at}.Version(), "b50d7112a848deeec6887ff0e5f2fda8"},
		{"a bare user", User{Name: "bob", CreatedAt: at}.Version(), "cc9b708973e5cfba4d9789929da5888d"},
		{"a group", Group{Name: "ops", Roles: []string{"read-only", "auditor"}, CreatedAt: at}.Version(), "6b684fce5dedec6ff4e4a609c7fb2215"},
	} {
		if c.got != c.want {
			t.Errorf("%s: version %s, want %s", c.name, c.got, c.want)
		}
	}
}
