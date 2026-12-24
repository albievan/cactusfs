package adminapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// TestBucketTagRulesS3OriginalFilename: the setting s3_original_filename of
// PUT and GET /buckets/{bucket}/tag-rules (ADR-0054 item 12) round-trips;
// on, it is stored as tag rules of version 2, off - or left out by a client
// of an earlier release - as version 1, which earlier releases read; and
// the change is audited as a tag-rules change, once for one
// Idempotency-Key.
func TestBucketTagRulesS3OriginalFilename(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	path := "/buckets/some-bucket/tag-rules"
	tests := []struct {
		name    string
		body    map[string]any
		want    string
		version int
		audited string
	}{
		{
			name:    "on",
			body:    map[string]any{"lowercase": true, "catalogue_only": false, "required": []any{}, "s3_original_filename": true},
			want:    `{"catalogue_only":false,"lowercase":true,"required":[],"s3_original_filename":true}`,
			version: 2, audited: "true",
		},
		{
			name:    "off",
			body:    map[string]any{"lowercase": true, "catalogue_only": false, "required": []any{}, "s3_original_filename": false},
			want:    `{"catalogue_only":false,"lowercase":true,"required":[],"s3_original_filename":false}`,
			version: 1, audited: "false",
		},
		{
			name:    "on again, with a required tag",
			body:    map[string]any{"lowercase": false, "catalogue_only": false, "required": []any{map[string]any{"key": "original_filename"}}, "s3_original_filename": true},
			want:    `{"catalogue_only":false,"lowercase":false,"required":[{"key":"original_filename"}],"s3_original_filename":true}`,
			version: 2, audited: "true",
		},
		{
			name:    "left out by a client of an earlier release: off",
			body:    map[string]any{"lowercase": false, "catalogue_only": true, "required": []any{}},
			want:    `{"catalogue_only":true,"lowercase":false,"required":[],"s3_original_filename":false}`,
			version: 1, audited: "false",
		},
	}
	for i, tt := range tests {
		start := len(f.trail())
		put := call{method: "PUT", path: path, body: tt.body, headers: map[string]string{"Idempotency-Key": fmt.Sprintf("s3-name-%d", i)}}
		r := f.must(http.StatusOK, put)
		if got := strings.TrimSpace(string(r.body)); got != tt.want {
			t.Errorf("%s: PUT answered %s, want %s", tt.name, got, tt.want)
		}
		if again := f.must(http.StatusOK, put); again.header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("%s: the repeat of the PUT was not replayed", tt.name)
		}
		if got := f.must(http.StatusOK, call{method: "GET", path: path}); strings.TrimSpace(string(got.body)) != tt.want {
			t.Errorf("%s: GET = %s, want %s", tt.name, got.body, tt.want)
		}
		stored, err := f.meta.GetBucketConfig(t.Context(), "some-bucket", bucket.ConfigTagRules)
		var doc struct {
			Version int `json:"version"`
		}
		if err != nil || json.Unmarshal(stored, &doc) != nil || doc.Version != tt.version {
			t.Errorf("%s: stored %s (%v), want version %d", tt.name, stored, err, tt.version)
		}
		var records []audit.Record
		for _, rec := range f.trail()[start:] {
			if rec.Action == string(iam.ActionPutBucketTagRules) && rec.Outcome == audit.Succeeded {
				records = append(records, rec)
			}
		}
		if len(records) != 1 || records[0].Details["s3_original_filename"] != tt.audited {
			t.Errorf("step %d %s: audited %+v, want one record with s3_original_filename=%s", i, tt.name, records, tt.audited)
		}
	}
	// A value that is no boolean is refused, and the rules are kept.
	r := f.must(http.StatusBadRequest, call{method: "PUT", path: path, body: map[string]any{
		"lowercase": false, "catalogue_only": false, "required": []any{}, "s3_original_filename": "yes",
	}})
	if p := r.problem(t); p["code"] != "InvalidArgument" {
		t.Errorf("a setting that is no boolean: problem = %s", r.body)
	}
	if got := f.must(http.StatusOK, call{method: "GET", path: path}); strings.TrimSpace(string(got.body)) != tests[len(tests)-1].want {
		t.Errorf("the rules after a refused PUT = %s", got.body)
	}
}
