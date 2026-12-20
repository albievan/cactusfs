package iam_test

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// The actions and the capability of files sent by email (PLAN AT.3,
// ADR-0051).

var shared = iam.Resource{Bucket: "photos", Key: "2026/report.pdf"}

// TestShareByEmailIsNotInObjectWildcards: no grant of reading, writing or
// "anything about objects" gives s3:ShareByEmail; "s3:*", "*" and
// "s3:Share*" do.
func TestShareByEmailIsNotInObjectWildcards(t *testing.T) {
	t.Parallel()
	for pattern, want := range map[string]bool{
		"s3:*Object*":        false,
		"s3:Get*":            false,
		"s3:Put*":            false,
		"s3:*Object":         false,
		"s3:GetObject":       false,
		"s3:*Email":          true,
		"s3:Share*":          true,
		"s3:ShareByEmail":    true,
		"s3:sharebyemail":    true,
		"s3:*":               true,
		"*":                  true,
		"admin:*":            false,
		"admin:ShareByEmail": false,
	} {
		policy := mustPolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["`+pattern+`"],"Resource":["*"]}]}`)
		err := decide(user("alice", policy), iam.ActionShareByEmail, shared)
		if want != (err == nil) {
			t.Errorf("%s: allowed %v, want %v (%v)", pattern, err == nil, want, err)
		}
	}
}

// TestBuiltInRolesAndShareByEmail: who holds the actions of sending by
// email among the built-in roles, whose text is unchanged.
func TestBuiltInRolesAndShareByEmail(t *testing.T) {
	t.Parallel()
	one := iam.Resource{Admin: "email-share/0123"}
	for _, c := range []struct {
		action   iam.Action
		resource iam.Resource
		holders  []string
	}{
		{iam.ActionShareByEmail, shared, []string{iam.RoleClusterAdmin, iam.RoleBucketAdmin}},
		{iam.ActionListEmailShares, iam.Resource{Admin: "email-shares"}, []string{iam.RoleClusterAdmin, iam.RoleAuditor}},
		{iam.ActionGetEmailShare, one, []string{iam.RoleClusterAdmin, iam.RoleAuditor}},
		{iam.ActionRevokeEmailShare, one, []string{iam.RoleClusterAdmin}},
		{iam.ActionGetSharingSettings, iam.Resource{Admin: "sharing-settings"}, []string{iam.RoleClusterAdmin, iam.RoleAuditor}},
		{iam.ActionPutSharingSettings, iam.Resource{Admin: "sharing-settings"}, []string{iam.RoleClusterAdmin}},
	} {
		for role, policy := range iam.BuiltInPolicies() {
			holds := false
			for _, holder := range c.holders {
				holds = holds || holder == role
			}
			if err := decide(user("alice", policy), c.action, c.resource); holds != (err == nil) {
				t.Errorf("%s: %s holds it %v, want %v", c.action, role, err == nil, holds)
			}
		}
		entry, ok := iam.LookupAction(c.action)
		if !ok || !entry.AskedOn(c.resource) {
			t.Errorf("%s is not in the catalogue, or not asked on %s", c.action, c.resource)
		}
	}
}

// TestShareCapabilityIsNarrow: a share principal may receive its own share
// and nothing else; nobody else may receive one; no policy can name the
// action.
func TestShareCapabilityIsNarrow(t *testing.T) {
	t.Parallel()
	recipient := iam.Principal{Share: "s1"}
	own := iam.Resource{Share: "s1"}
	everything := mustPolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["*"],"Resource":["*"]}]}`)
	public, err := iam.ParseBucketPolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::photos/*"]}]}`), "photos")
	if err != nil {
		t.Fatal(err)
	}
	withUser := recipient
	withUser.User = "alice"
	withUser.Policies = []iam.Document{everything}
	withKey := recipient
	withKey.AccessKeyID = "AKIAEXAMPLE000000000"
	withRoot, withNode, withService := recipient, recipient, recipient
	withRoot.Root, withNode.NodeID, withService.Service = true, "node-a", iam.ServiceReplication
	for _, c := range []struct {
		name   string
		req    iam.Request
		allows bool
	}{
		{"its own share", iam.Request{Principal: recipient, Action: iam.ActionReceiveShare, Resource: own}, true},
		{"another share", iam.Request{Principal: recipient, Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s2"}}, false},
		{"its share named with more", iam.Request{Principal: recipient, Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s1", Bucket: "photos"}}, false},
		{"the object it was made of", iam.Request{Principal: recipient, Action: iam.ActionGetObject, Resource: shared}, false},
		{"an object a bucket policy opens to anyone", iam.Request{Principal: recipient, Action: iam.ActionGetObject, Resource: shared, BucketPolicy: &public}, false},
		{"sending it on", iam.Request{Principal: recipient, Action: iam.ActionShareByEmail, Resource: shared}, false},
		{"listing buckets", iam.Request{Principal: recipient, Action: iam.ActionListAllMyBuckets, Resource: iam.Resource{}}, false},
		{"an admin action", iam.Request{Principal: recipient, Action: iam.ActionGetEmailShare, Resource: iam.Resource{Admin: "email-share/s1"}}, false},
		{"a share principal with a user", iam.Request{Principal: withUser, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"a share principal with a user, anything", iam.Request{Principal: withUser, Action: iam.ActionGetObject, Resource: shared}, false},
		{"a share principal with a key", iam.Request{Principal: withKey, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"a share principal that is root", iam.Request{Principal: withRoot, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"a share principal that is a node", iam.Request{Principal: withNode, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"a share principal that is a service", iam.Request{Principal: withService, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"root receiving a share", iam.Request{Principal: iam.Principal{Root: true, AccessKeyID: "AKIAROOT000000000000"}, Action: iam.ActionReceiveShare, Resource: own}, false},
		{"a user allowed everything", iam.Request{Principal: user("alice", everything), Action: iam.ActionReceiveShare, Resource: own}, false},
		{"anonymous", iam.Request{Action: iam.ActionReceiveShare, Resource: own}, false},
		{"anonymous with a bucket policy", iam.Request{Action: iam.ActionReceiveShare, Resource: own, BucketPolicy: &public}, false},
	} {
		c.req.Now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		err := iam.Decide(c.req)
		if c.allows != (err == nil) {
			t.Errorf("%s: allowed %v, want %v (%v)", c.name, err == nil, c.allows, err)
		}
		if err != nil && !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("%s: a refusal that is no denial: %v", c.name, err)
		}
		if source, _ := iam.Evaluate(c.req); source != iam.SourceRule && c.req.Principal.Share != "" {
			t.Errorf("%s: decided by %s, not by a rule", c.name, source)
		}
	}
	if recipient.Anonymous() || recipient.Name() != "share/s1" || own.String() != "arn:cactusfs:share:::share/s1" {
		t.Errorf("a share principal: anonymous %v, named %q, its share %s", recipient.Anonymous(), recipient.Name(), own)
	}

	// No policy can name the action, its resource or its service.
	for _, document := range []string{
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["share:Receive"],"Resource":["*"]}]}`,
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["share:*"],"Resource":["*"]}]}`,
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:cactusfs:share:::share/s1"]}]}`,
	} {
		if _, err := iam.ParsePolicy([]byte(document)); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a policy was taken: %s (%v)", document, err)
		}
		if _, err := iam.ParseBucketPolicy([]byte(document), "photos"); err == nil {
			t.Errorf("a bucket policy was taken: %s", document)
		}
	}
	if _, ok := iam.LookupAction(iam.ActionReceiveShare); ok {
		t.Error("share:Receive is in the catalogue")
	}
}

// TestASenderOwnsTheirShares: a user with no policy that names the
// actions of shares may list, read and revoke the shares the use case says
// they sent; nobody else is given them by that; a policy's Deny and an API
// key's own policy still hold.
func TestASenderOwnsTheirShares(t *testing.T) {
	t.Parallel()
	readOnly := []iam.Document{iam.BuiltInPolicies()[iam.RoleReadOnly]}
	scoped := mustPolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/*"}]}`)
	deny := mustPolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"admin:*EmailShare*","Resource":"*"}]}`)
	one := iam.Resource{Admin: "email-share/0123"}
	list := iam.Resource{Admin: "email-shares"}
	for _, c := range []struct {
		name    string
		p       iam.Principal
		action  iam.Action
		res     iam.Resource
		sender  string
		allowed bool
	}{
		{"the sender reads", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionGetEmailShare, one, "user/alice", true},
		{"the sender revokes", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionRevokeEmailShare, one, "user/alice", true},
		{"the sender lists their own", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionListEmailShares, list, "user/alice", true},
		{"another user's share", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionGetEmailShare, one, "user/bob", false},
		{"no sender named", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionGetEmailShare, one, "", false},
		{"another action", iam.Principal{User: "alice", Policies: readOnly}, iam.ActionGetActivity, iam.Resource{Admin: "activity/x"}, "user/alice", false},
		{"a key scoped to reading objects", iam.Principal{User: "alice", AccessKeyID: "AKIA", Policies: readOnly, Boundary: &scoped}, iam.ActionGetEmailShare, one, "user/alice", false},
		{"a key scoped to reading objects revokes", iam.Principal{User: "alice", AccessKeyID: "AKIA", Policies: readOnly, Boundary: &scoped}, iam.ActionRevokeEmailShare, one, "user/alice", false},
		{"a Deny of the sender's", iam.Principal{User: "alice", Policies: []iam.Document{deny}}, iam.ActionGetEmailShare, one, "user/alice", false},
		{"a locked session", iam.Principal{User: "alice", Policies: readOnly, LockedSession: true}, iam.ActionGetEmailShare, one, "user/alice", false},
	} {
		err := iam.Decide(iam.Request{Principal: c.p, Action: c.action, Resource: c.res, ShareSender: c.sender, Now: time.Now()})
		if (err == nil) != c.allowed {
			t.Errorf("%s: %v, want allowed %v", c.name, err, c.allowed)
		}
		if err != nil && !errors.Is(err, domain.ErrAccessDenied) && !errors.Is(err, domain.ErrSessionLocked) {
			t.Errorf("%s: %v is no refusal", c.name, err)
		}
	}
}
