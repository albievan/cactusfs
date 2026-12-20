package app_test

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestShareCapabilityThroughTheAuthorizer: the single authorizer lets the
// recipient of a file sent by email (a share principal, ADR-0051) receive
// its own share and nothing else, reads no bucket policy for it - even one
// that opens the bucket to anyone - and lets nobody else receive a share.
func TestShareCapabilityThroughTheAuthorizer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	meta, clock := porttest.NewMemMetadata(), porttest.NewClock(testNow)
	if err := meta.CreateBucket(ctx, bucket.Bucket{Name: "site", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	open := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/*"}]}`
	if err := meta.SetBucketConfig(ctx, "site", bucket.ConfigPolicy, []byte(open)); err != nil {
		t.Fatal(err)
	}
	source := &countingPolicies{meta: meta, clock: clock}
	authz := app.NewAuthorizer(slog.New(slog.DiscardHandler), clock, nil).WithBucketPolicies(source)
	recipient := iam.Principal{Share: "s1"}
	object := iam.Resource{Bucket: "site", Key: "report.pdf"}
	for _, c := range []struct {
		name string
		req  iam.Request
		want bool
	}{
		{"its own share", iam.Request{Principal: recipient, Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s1"}}, true},
		{"another share", iam.Request{Principal: recipient, Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s2"}}, false},
		{"an object the bucket opens to anyone", iam.Request{Principal: recipient, Action: iam.ActionGetObject, Resource: object}, false},
		{"sending it on", iam.Request{Principal: recipient, Action: iam.ActionShareByEmail, Resource: object}, false},
		{"root receiving a share", iam.Request{Principal: porttest.Root(), Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s1"}}, false},
		{"anonymous receiving a share", iam.Request{Action: iam.ActionReceiveShare, Resource: iam.Resource{Share: "s1"}}, false},
	} {
		allowed, err := authz.Allowed(ctx, c.req)
		if err != nil || allowed != c.want {
			t.Errorf("%s: Allowed = %v, %v; want %v", c.name, allowed, err, c.want)
		}
		if err := authz.Authorize(ctx, c.req); c.want != (err == nil) || (err != nil && !errors.Is(err, domain.ErrAccessDenied)) {
			t.Errorf("%s: Authorize = %v", c.name, err)
		}
	}
	// Only the anonymous caller's request about the bucket's object would
	// read its policy, and none was made: the share principal read none.
	if one, all := source.one.Load(), source.all.Load(); one != 0 || all != 0 {
		t.Errorf("a share principal's requests read %d bucket policies and %d pages", one, all)
	}
}
