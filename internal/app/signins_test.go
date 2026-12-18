package app_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// The last sign-in and every API key (PLAN AP.4, ADR-0047).

// TestSignInRecordsTheTime: a successful sign-in records when it was made,
// with the session it opens; a wrong password, too many attempts, a
// disabled user, an unlock and an upload lease record nothing; below
// metadata level 14 nothing is recorded, and the sign-in works.
func TestSignInRecordsTheTime(t *testing.T) {
	t.Parallel()
	const password = "correct horse battery"
	tests := []struct {
		name string
		// level is the identities' metadata level; 0 the newest.
		level int
		// act does what is tested to alice, who exists with the password.
		act    func(t *testing.T, f *iamFixture) error
		want   error
		signed bool
	}{
		{
			name: "a successful sign-in",
			act: func(t *testing.T, f *iamFixture) error {
				_, err := f.sessions.SignIn(t.Context(), "alice", password, session("198.51.100.7"))
				return err
			},
			signed: true,
		},
		{
			name: "a wrong password",
			act: func(t *testing.T, f *iamFixture) error {
				_, err := f.sessions.SignIn(t.Context(), "alice", "wrong", session("198.51.100.7"))
				return err
			},
			want: domain.ErrAccessDenied,
		},
		{
			name: "too many attempts",
			act: func(t *testing.T, f *iamFixture) error {
				for range 50 {
					if _, err := f.sessions.SignIn(t.Context(), "alice", "wrong", session("198.51.100.8")); errors.Is(err, domain.ErrTooManyAttempts) {
						break
					}
				}
				_, err := f.sessions.SignIn(t.Context(), "alice", password, session("198.51.100.8"))
				return err
			},
			want: domain.ErrTooManyAttempts,
		},
		{
			name: "a disabled user",
			act: func(t *testing.T, f *iamFixture) error {
				u, err := f.store.GetUser(t.Context(), "alice")
				if err != nil {
					return err
				}
				u.Disabled = true
				if err := f.store.PutUser(t.Context(), u, false, audit.Record{}); err != nil {
					return err
				}
				_, err = f.sessions.SignIn(t.Context(), "alice", password, session("198.51.100.7"))
				return err
			},
			want: domain.ErrAccessDenied,
		},
		{
			name:  "a sign-in below level 14",
			level: ports.Level13,
			act: func(t *testing.T, f *iamFixture) error {
				_, err := f.sessions.SignIn(t.Context(), "alice", password, session("198.51.100.7"))
				return err
			},
		},
		{
			name: "a session put that is no sign-in",
			act: func(t *testing.T, f *iamFixture) error {
				return f.store.PutSession(t.Context(), ports.Session{TokenHash: "lease-1", User: "alice", ExpiresAt: testNow.Add(time.Hour)}, audit.Record{})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newIAMFixture(t)
			f.store.IAMLevel = tt.level
			if _, err := f.iam.CreateUser(t.Context(), f.root, app.UserInput{Name: "alice", Password: password, Roles: []string{iam.RoleReadOnly}}); err != nil {
				t.Fatal(err)
			}
			f.clock.Advance(time.Minute)
			err := tt.act(t, f)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("%s = %v, want %v", tt.name, err, tt.want)
			}
			got, err := f.iam.GetUser(t.Context(), f.root, "alice")
			if err != nil {
				t.Fatal(err)
			}
			if tt.signed != !got.LastSignInAt.IsZero() || tt.signed && !got.LastSignInAt.Equal(f.clock.Now().UTC()) {
				t.Errorf("after %s alice last signed in at %v, want recorded: %v (at %v)", tt.name, got.LastSignInAt, tt.signed, f.clock.Now())
			}
			if users, err := f.iam.ListUsers(t.Context(), f.root); err != nil || len(users) != 1 || !users[0].LastSignInAt.Equal(got.LastSignInAt) {
				t.Errorf("ListUsers = %+v, %v", users, err)
			}
		})
	}
}

// TestListAllAPIKeys: every key, with its owner and no secret in any form,
// sorted by owner and key, to whoever may list the keys of the users as a
// whole - cluster-admin and auditor; a grant on one user's keys, read-only
// and anonymous are refused once, and audited.
func TestListAllAPIKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newIAMFixture(t)
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"admin:ListAPIKeys","Resource":"arn:cactusfs:admin:::user/alice"}]}`
	if err := f.iam.PutPolicy(ctx, f.root, "alice-keys", []byte(policy), true); err != nil {
		t.Fatal(err)
	}
	if err := f.iam.PutRole(ctx, f.root, iam.Role{Name: "alice-keys", Policies: []string{"alice-keys"}}, true); err != nil {
		t.Fatal(err)
	}
	f.user(t, "carol", iam.RoleReadOnly)
	f.user(t, "alice", iam.RoleReadWrite)
	if _, _, err := f.iam.CreateAPIKey(ctx, f.root, app.APIKeyInput{Owner: "alice", Description: "second"}); err != nil {
		t.Fatal(err)
	}
	admin := f.as(t, f.user(t, "admin2", iam.RoleClusterAdmin))
	auditor := f.as(t, f.user(t, "watcher", iam.RoleAuditor))
	helpdesk := f.as(t, f.user(t, "helpdesk", "alice-keys"))
	reader := f.as(t, f.user(t, "reader", iam.RoleReadOnly))
	stored, err := f.store.ListAPIKeys(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		principal iam.Principal
		want      error
	}{
		{"root", f.root, nil},
		{"a cluster-admin", admin, nil},
		{"an auditor", auditor, nil},
		{"a grant on alice's keys only", helpdesk, domain.ErrAccessDenied},
		{"read-only", reader, domain.ErrAccessDenied},
		{"nobody", iam.Principal{Session: session("203.0.113.9")}, domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		before := len(f.trail(t))
		keys, err := f.iam.ListAllAPIKeys(ctx, tt.principal)
		if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
			continue
		}
		denied := 0
		for _, r := range f.trail(t)[before:] {
			if r.Outcome == audit.Denied && r.Action == string(iam.ActionListKeys) && r.Resource == "arn:cactusfs:admin:::user" {
				denied++
			}
		}
		if tt.want != nil {
			if denied != 1 || keys != nil {
				t.Errorf("%s: %d denials audited, %d keys answered", tt.name, denied, len(keys))
			}
			continue
		}
		if len(keys) != len(stored) {
			t.Errorf("%s: %d keys of %d", tt.name, len(keys), len(stored))
		}
		if !slices.IsSortedFunc(keys, func(a, b iam.APIKey) int {
			return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.AccessKeyID, b.AccessKeyID))
		}) {
			t.Errorf("%s: the keys are not sorted by owner and key", tt.name)
		}
		for _, k := range keys {
			if k.Owner == "" || len(k.Secret.Ciphertext)+len(k.Secret.WrappedKey)+len(k.Secret.Nonce) != 0 || k.Secret.KMSKeyID != "" {
				t.Errorf("%s: a key is listed with its secret or without its owner: %+v", tt.name, k)
			}
		}
	}
	// The store's sealed secrets are untouched by the listing.
	if again, _ := f.store.ListAPIKeys(ctx, ""); len(again) == 0 || len(again[0].Secret.Ciphertext) == 0 {
		t.Error("listing every key cleared a secret in the store")
	}
}
