package app_test

import (
	"errors"
	"strconv"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// TestUploadSettings: the deployment's default upload limit is read by
// whoever holds admin:GetUploadSettings - the auditor among them - and
// changed only by whoever holds admin:PutUploadSettings, asked before the
// settings are looked at; a default out of 1 byte to 5 TiB is refused and
// nothing is changed; below metadata level 13 both are unavailable; a change
// is audited with the default in bytes, and a refusal of the authorizer is
// audited as one.
func TestUploadSettings(t *testing.T) {
	t.Parallel()
	reader := iam.Principal{AccessKeyID: "G", User: "gus", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleAuditor]}}
	admin := iam.Principal{AccessKeyID: "C", User: "cat", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleClusterAdmin]}}
	bucketAdmin := iam.Principal{AccessKeyID: "B", User: "bea", Policies: []iam.Document{iam.BuiltInPolicies()[iam.RoleBucketAdmin]}}
	const eightMiB = 8 << 20
	tests := []struct {
		name      string
		level     int
		principal iam.Principal
		put       *object.UploadSettings
		noAuditor bool
		want      object.UploadSettings
		wantErr   error
	}{
		{name: "the default", principal: reader, want: object.DefaultUploadSettings()},
		{name: "changed by a cluster admin", principal: admin, put: &object.UploadSettings{DefaultMaxBytes: eightMiB}, want: object.UploadSettings{DefaultMaxBytes: eightMiB}},
		{name: "1 byte", principal: admin, put: &object.UploadSettings{DefaultMaxBytes: 1}, want: object.UploadSettings{DefaultMaxBytes: 1}},
		{name: "5 TiB", principal: admin, put: &object.UploadSettings{DefaultMaxBytes: object.MaxMultipartSize}, want: object.DefaultUploadSettings()},
		{name: "the auditor may not change them", principal: reader, put: &object.UploadSettings{DefaultMaxBytes: eightMiB}, wantErr: domain.ErrAccessDenied},
		{name: "a bucket admin may not read them", principal: bucketAdmin, wantErr: domain.ErrAccessDenied},
		{name: "a default of nothing", principal: admin, put: &object.UploadSettings{}, wantErr: domain.ErrInvalidArgument},
		{name: "a default below nothing", principal: admin, put: &object.UploadSettings{DefaultMaxBytes: -1}, wantErr: domain.ErrInvalidArgument},
		{name: "a default above 5 TiB", principal: admin, put: &object.UploadSettings{DefaultMaxBytes: object.MaxMultipartSize + 1}, wantErr: domain.ErrInvalidArgument},
		{name: "a bad default asked by whom may not", principal: reader, put: &object.UploadSettings{DefaultMaxBytes: -1}, wantErr: domain.ErrAccessDenied},
		{name: "read below level 13", level: ports.Level12, principal: reader, wantErr: domain.ErrUnavailable},
		{name: "changed below level 13", level: ports.Level12, principal: admin, put: &object.UploadSettings{DefaultMaxBytes: eightMiB}, wantErr: domain.ErrUnavailable},
		{name: "without an audit trail", principal: admin, noAuditor: true, put: &object.UploadSettings{DefaultMaxBytes: eightMiB}, wantErr: domain.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newSubBucketFixture(t)
			f.trail.IAMLevel = tt.level
			auditor := f.auditor
			if tt.noAuditor {
				auditor = nil
			}
			svc := app.NewUploadSettingsService(f.trail, f.authz, auditor)
			var got object.UploadSettings
			var err error
			if tt.put != nil {
				got, err = svc.Put(ctx, tt.principal, *tt.put)
			} else {
				got, err = svc.Get(ctx, tt.principal)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("= %+v, %v, want %v", got, err, tt.wantErr)
				}
				if errors.Is(tt.wantErr, domain.ErrAccessDenied) {
					wantRecord(t, f.records(t), map[bool]iam.Action{true: iam.ActionPutUploadSettings, false: iam.ActionGetUploadSettings}[tt.put != nil], audit.Denied)
				}
				for _, r := range f.records(t) {
					if r.Action == string(iam.ActionPutUploadSettings) && r.Outcome == audit.Succeeded {
						t.Errorf("a refused change was audited as made: %+v", r)
					}
				}
				if limit, err := f.trail.UploadLimitOf(ctx, ""); err != nil || limit.Settings != object.DefaultUploadSettings() {
					t.Errorf("a refused change kept %+v, %v", limit, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("= %+v, %v, want %+v", got, err, tt.want)
			}
			if tt.put == nil {
				return
			}
			if kept, err := svc.Get(ctx, admin); err != nil || kept != tt.want {
				t.Errorf("Get after Put = %+v, %v", kept, err)
			}
			record := wantRecord(t, f.records(t), iam.ActionPutUploadSettings, audit.Succeeded)
			if record.Details["default_max_upload_bytes"] != strconv.FormatInt(tt.want.DefaultMaxBytes, 10) || record.Resource != "arn:cactusfs:admin:::upload-settings" {
				t.Errorf("the record is %+v", record)
			}
		})
	}
}
