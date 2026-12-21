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

// TestAUsersShareLimitsAreValidated (ADR-0053): each of a user's own limits
// of sending by email is 0 - the global setting - or within the bounds of
// the global settings: 1 byte to 64 GiB, 1 to 1000 a day.
func TestAUsersShareLimitsAreValidated(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		bytes  int64
		perDay int
		valid  bool
	}{
		{"none: the global settings", 0, 0, true},
		{"one byte", 1, 0, true},
		{"64 GiB", MaxShareObjectBytes, 0, true},
		{"one a day", 0, 1, true},
		{"1000 a day", 0, MaxSharesPerDay, true},
		{"both", 8 << 30, 50, true},
		{"negative bytes", -1, 0, false},
		{"one byte over 64 GiB", MaxShareObjectBytes + 1, 0, false},
		{"negative a day", 0, -1, false},
		{"1001 a day", 0, MaxSharesPerDay + 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for name, err := range map[string]error{
				"ValidateShareLimits": ValidateShareLimits(tt.bytes, tt.perDay),
				"User.Validate":       User{Name: "alice", MaxShareBytes: tt.bytes, MaxSharesPerDay: tt.perDay}.Validate(),
			} {
				if tt.valid != (err == nil) || err != nil && !errors.Is(err, domain.ErrInvalidArgument) {
					t.Errorf("%s(%d, %d) = %v, want valid %v", name, tt.bytes, tt.perDay, err, tt.valid)
				}
			}
		})
	}
	if MaxShareObjectBytes != 64<<30 || MaxSharesPerDay != 1000 {
		t.Errorf("the bounds are %d bytes and %d a day", int64(MaxShareObjectBytes), MaxSharesPerDay)
	}
}

// TestAUserWithoutShareLimitsKeepsItsVersion (ADR-0053): the version of a
// user without sharing limits of their own is what 0.15.0 computes, with or
// without an upload limit; either sharing limit, when set, changes it, and
// no user with one reads as a user with another.
func TestAUserWithoutShareLimitsKeepsItsVersion(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 123456789, time.UTC)
	bare := User{Name: "bob", CreatedAt: at}
	uploads := bare
	uploads.MaxUploadBytes = 8 << 20
	for _, c := range []struct {
		name string
		user User
		want string
	}{
		// As TestVersionsArePinned and TestAUserWithoutALimitKeepsItsVersion.
		{"a bare user", bare, "cc9b708973e5cfba4d9789929da5888d"},
		{"a user with an upload limit", uploads, "666a8728494b1dfb7603bd2b9e0de22f"},
	} {
		if got := c.user.Version(); got != c.want {
			t.Errorf("%s: version %s, want %s", c.name, got, c.want)
		}
	}
	with := func(base User, bytes int64, perDay int) User {
		base.MaxShareBytes, base.MaxSharesPerDay = bytes, perDay
		return base
	}
	versions := map[string]string{}
	for name, u := range map[string]User{
		"bare":                          bare,
		"uploads":                       uploads,
		"8 MiB to send":                 with(bare, 8<<20, 0),
		"16 MiB to send":                with(bare, 16<<20, 0),
		"5 a day":                       with(bare, 0, 5),
		"6 a day":                       with(bare, 0, 6),
		"8 MiB to send and 5 a day":     with(bare, 8<<20, 5),
		"uploads and 8 MiB to send":     with(uploads, 8<<20, 0),
		"uploads, 8 MiB to send, 5/day": with(uploads, 8<<20, 5),
	} {
		v := u.Version()
		for other, seen := range versions {
			if seen == v {
				t.Errorf("%s and %s have one version", name, other)
			}
		}
		versions[name] = v
	}
	// Pinned: from schema 17 every member computes it alike.
	if got, want := with(bare, 8<<20, 5).Version(), "7e98a036a85176eea37d1d15c3ac5222"; got != want {
		t.Errorf("a version of a user with sharing limits is %s, want %s", got, want)
	}
}
