package iam

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// TestAUserUploadLimitIsValidated (ADR-0046): a user's limit is 0 - the
// deployment's default - or 1 byte to 5 TiB.
func TestAUserUploadLimitIsValidated(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		limit int64
		valid bool
	}{
		{"none: the default", 0, true},
		{"one byte", 1, true},
		{"8 MiB", 8 << 20, true},
		{"5 TiB", object.MaxMultipartSize, true},
		{"negative", -1, false},
		{"one byte over 5 TiB", object.MaxMultipartSize + 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := User{Name: "alice", MaxUploadBytes: tt.limit}.Validate()
			if tt.valid != (err == nil) {
				t.Fatalf("Validate with %d = %v, want valid %v", tt.limit, err, tt.valid)
			}
			if err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("Validate with %d = %v, want ErrInvalidArgument", tt.limit, err)
			}
		})
	}
}

// TestAUserWithoutALimitKeepsItsVersion (ADR-0046): the version of a user
// without an upload limit is what 0.10.0 computes, byte for byte - members of
// both releases compute it where an entry is applied - and a limit, when
// set, changes it.
func TestAUserWithoutALimitKeepsItsVersion(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 123456789, time.UTC)
	full := User{Name: "alice", Groups: []string{"ops"}, Roles: []string{"read-only"}, Policies: []string{"p"}, Disabled: true, Email: "a@example.com", PasswordHash: "h", CreatedAt: at}
	bare := User{Name: "bob", CreatedAt: at}
	tests := []struct {
		name string
		user User
		want string
	}{
		// The versions of 0.10.0 (ca18e29), as TestVersionsArePinned holds.
		{"a user with everything, no limit", full, "b50d7112a848deeec6887ff0e5f2fda8"},
		{"a bare user, no limit", bare, "cc9b708973e5cfba4d9789929da5888d"},
	}
	for _, tt := range tests {
		if got := tt.user.Version(); got != tt.want {
			t.Errorf("%s: version %s, want %s", tt.name, got, tt.want)
		}
	}
	limited := bare
	limited.MaxUploadBytes = 8 << 20
	other := bare
	other.MaxUploadBytes = 16 << 20
	if limited.Version() == bare.Version() || limited.Version() == other.Version() {
		t.Error("a user's upload limit does not change its version")
	}
	// Pinned too: from schema 13 every member computes it alike.
	if got, want := limited.Version(), "666a8728494b1dfb7603bd2b9e0de22f"; got != want {
		t.Errorf("a limited user's version %s, want %s", got, want)
	}
}

// TestAUsersVersionIgnoresTheLastSignIn (ADR-0047): signing in changes no
// version an administrator's If-Match was read at.
func TestAUsersVersionIgnoresTheLastSignIn(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	u := User{Name: "alice", Roles: []string{RoleReadOnly}, CreatedAt: at}
	signedIn := u
	signedIn.LastSignInAt = at.Add(time.Hour)
	if u.Version() != signedIn.Version() {
		t.Errorf("a sign-in changes the version: %s, %s", u.Version(), signedIn.Version())
	}
	if err := signedIn.Validate(); err != nil {
		t.Errorf("a user who signed in is not valid: %v", err)
	}
}
