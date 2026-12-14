package iam_test

import (
	"testing"

	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestActivityByOwnership: who started an activity may see and stop it when
// no policy speaks of it (PLAN Goal AG); a Deny still refuses them, an API
// key's inline policy must still allow it, and others need the action. The
// auditor sees every activity and stops none.
func TestActivityByOwnership(t *testing.T) {
	t.Parallel()
	doc := func(effect, action, resource string) iam.Document {
		return mustPolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"`+effect+`","Action":"`+action+`","Resource":"`+resource+`"}]}`)
	}
	const id = "0123456789abcdef0123456789abcdef"
	readWrite := iam.BuiltInPolicies()[iam.RoleReadWrite]
	auditor := iam.BuiltInPolicies()[iam.RoleAuditor]
	clusterAdmin := iam.BuiltInPolicies()[iam.RoleClusterAdmin]
	denyStop := doc("Deny", "admin:CancelActivity", "*")
	denyOther := doc("Deny", "admin:CancelActivity", "arn:cactusfs:admin:::activity/ffffffffffffffffffffffffffffffff")
	allowStop := doc("Allow", "admin:*Activity", "arn:cactusfs:admin:::activity/*")
	boundary := doc("Allow", "s3:*", "*")
	alice := func(policies ...iam.Document) iam.Principal { return user("alice", policies...) }
	keyed := alice(readWrite)
	keyed.Boundary = &boundary
	locked := alice(readWrite)
	locked.LockedSession = true

	tests := []struct {
		name      string
		principal iam.Principal
		initiator string
		see, stop bool
	}{
		{"owner, policies silent", alice(readWrite), "user/alice", true, true},
		{"owner without any policy", alice(), "user/alice", true, true},
		{"owner, stopping denied", alice(readWrite, denyStop), "user/alice", true, false},
		{"owner, another activity denied", alice(readWrite, denyOther), "user/alice", true, true},
		{"owner by a key whose policy lacks the actions", keyed, "user/alice", false, false},
		{"owner in a locked session", locked, "user/alice", false, false},
		{"another user's", alice(readWrite), "user/bob", false, false},
		{"the root key's", alice(readWrite), "", false, false},
		{"a name that only begins the same", alice(readWrite), "user/alice2", false, false},
		{"another's, allowed both", alice(allowStop), "user/bob", true, true},
		{"auditor", alice(auditor), "user/bob", true, false},
		{"cluster-admin", alice(clusterAdmin), "user/bob", true, true},
		{"root", iam.Principal{AccessKeyID: "ROOT", Root: true}, "user/bob", true, true},
		{"anonymous", iam.Principal{}, "user/", false, false},
		{"a key without a user", iam.Principal{AccessKeyID: "KEYX"}, "user/", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for action, want := range map[iam.Action]bool{iam.ActionGetActivity: tt.see, iam.ActionCancelActivity: tt.stop} {
				err := iam.Decide(iam.Request{
					Principal: tt.principal, Action: action, Resource: iam.Resource{Admin: "activity/" + id},
					Now: policyNow, Initiator: tt.initiator,
				})
				if (err == nil) != want {
					t.Errorf("%s: allowed = %v, want %v (%v)", action, err == nil, want, err)
				}
			}
		})
	}
	// The initiator speaks only for activities: a preview is not decided by it.
	if err := iam.Decide(iam.Request{
		Principal: alice(), Action: iam.ActionPreviewObject, Resource: iam.Resource{Bucket: "b", Key: "k"},
		Now: policyNow, Initiator: "user/alice",
	}); err == nil {
		t.Error("the initiator of an activity owned an object")
	}
}
