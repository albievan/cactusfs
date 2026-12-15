package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// keyIdentities answers one API key.
type keyIdentities struct{ created time.Time }

func (k keyIdentities) ResolveIdentity(_ context.Context, id string) (iam.Identity, error) {
	if id != "AKALICE" {
		return iam.Identity{}, domain.ErrCredentialNotFound
	}
	return iam.Identity{User: iam.User{Name: "alice", CreatedAt: k.created}, Key: iam.APIKey{AccessKeyID: id}}, nil
}

func (keyIdentities) ResolveUser(context.Context, string) (iam.Identity, error) {
	return iam.Identity{}, domain.ErrEntityNotFound
}

// TestInitiatorFor: only a user or the root key starts an activity or owns
// rules; a node's service or a node never does, whatever user it names.
func TestInitiatorFor(t *testing.T) {
	t.Parallel()
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		p       iam.Principal
		want    activity.Initiator
		wantErr error
	}{
		{name: "the root key", p: iam.Principal{AccessKeyID: "ROOT", Root: true}, want: activity.Initiator{AccessKeyID: "ROOT", Via: activity.ViaRoot}},
		{
			name: "a console user", p: iam.Principal{User: "alice", UserCreatedAt: created},
			want: activity.Initiator{User: "alice", UserCreatedAt: created, Via: activity.ViaConsole},
		},
		{
			name: "an API key", p: iam.Principal{User: "alice", AccessKeyID: "AKALICE"},
			want: activity.Initiator{User: "alice", UserCreatedAt: created, AccessKeyID: "AKALICE", Via: activity.ViaAPIKey},
		},
		{name: "a revoked key", p: iam.Principal{User: "alice", AccessKeyID: "AKGONE"}, wantErr: domain.ErrCredentialNotFound},
		{name: "a node's service naming a user", p: iam.Principal{Service: "lifecycle", User: "alice"}, wantErr: domain.ErrAccessDenied},
		{name: "a node naming a user", p: iam.Principal{NodeID: "n2", User: "alice"}, wantErr: domain.ErrAccessDenied},
		{name: "anonymous", p: iam.Principal{}, wantErr: domain.ErrAccessDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := initiatorFor(t.Context(), keyIdentities{created: created}, tt.p)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("initiatorFor = %+v, %v; want %v", got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("initiatorFor = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}
