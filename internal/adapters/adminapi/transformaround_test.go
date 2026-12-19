package adminapi_test

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// TestARuleWithSubBucketsAroundTheItem (PLAN Goal AQ): target_prefix and
// target_suffix are kept and answered as they were sent, stored as a
// document of version 3, shown by the test of a name with a key around the
// item; empty ones are left out; a path that is not one, or too deep, is
// 400; below metadata level 14 it is 503 and nothing changes.
func TestARuleWithSubBucketsAroundTheItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "citydeep"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/citydeep/subbuckets/inventory", body: map[string]any{}})
	path := "/buckets/photos/transformations"
	around := func(prefix, suffix string) map[string]any {
		rule := albiesRule("citydeep")
		rule["target_sub_bucket"] = "inventory"
		rule["target_prefix"], rule["target_suffix"] = prefix, suffix
		return rule
	}
	none := func(what string) {
		t.Helper()
		if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[]}` {
			t.Errorf("after %s the bucket has %s", what, got)
		}
	}

	// Refused, and nothing saved.
	for name, tt := range map[string]struct {
		prefix, suffix, code string
		depth                int
	}{
		"a prefix with an empty segment": {prefix: "north//aisle", code: "InvalidArgument"},
		"a suffix in capitals":           {suffix: "Photos", code: "InvalidArgument"},
		"a suffix that climbs":           {suffix: "..", code: "InvalidArgument"},
		"a path too long":                {prefix: strings.TrimSuffix(strings.Repeat(strings.Repeat("p", 63)+"/", 15), "/"), code: "InvalidArgument"},
		"the deepest level too deep":     {prefix: "north", suffix: "photos", depth: 3, code: "SubBucketTooDeep"},
	} {
		depth := 15
		if tt.depth != 0 {
			depth = tt.depth
		}
		f.must(http.StatusOK, call{method: "PUT", path: "/settings/sub-buckets", body: map[string]any{"max_depth": depth}})
		r := f.must(http.StatusBadRequest, call{method: "PUT", path: path, body: map[string]any{"rules": []any{around(tt.prefix, tt.suffix)}}})
		if p := r.problem(t); p["code"] != tt.code {
			t.Errorf("%s: problem = %s, want %s", name, r.body, tt.code)
		}
		none(name)
	}
	f.must(http.StatusOK, call{method: "PUT", path: "/settings/sub-buckets", body: map[string]any{"max_depth": 15}})

	// Saved and read back as sent: Albie's citydeep/inventory/<prefix>/<item>/<suffix>/<GUID>.<ext>.
	type rules struct {
		Rules []struct {
			TargetSubBucket *string `json:"target_sub_bucket"`
			TargetPrefix    *string `json:"target_prefix"`
			TargetSuffix    *string `json:"target_suffix"`
		} `json:"rules"`
	}
	set := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{around("north/aisle-2", "photos/raw"), around("", "")}}})
	for _, r := range []reply{set, f.must(http.StatusOK, call{method: "GET", path: path})} {
		var got rules
		r.decode(t, &got)
		if len(got.Rules) != 2 || got.Rules[0].TargetPrefix == nil || *got.Rules[0].TargetPrefix != "north/aisle-2" ||
			got.Rules[0].TargetSuffix == nil || *got.Rules[0].TargetSuffix != "photos/raw" ||
			got.Rules[1].TargetPrefix != nil || got.Rules[1].TargetSuffix != nil || got.Rules[1].TargetSubBucket == nil {
			t.Errorf("the rules = %s", r.body)
		}
		if bytes.Contains(r.body, []byte(`"target_prefix":""`)) || bytes.Contains(r.body, []byte(`"target_suffix":""`)) {
			t.Errorf("an empty prefix or suffix is answered: %s", r.body)
		}
	}
	document, err := f.meta.GetBucketConfig(t.Context(), "photos", bucket.ConfigTransformations)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := bucket.TransformationsDocumentVersion(document); err != nil || v != bucket.TransformationsVersion3 {
		t.Errorf("the stored document is of version %d, %v; want %d", v, err, bucket.TransformationsVersion3)
	}

	// The test of a name shows them and a key around the item.
	var tried struct {
		Results []struct {
			TargetSubBucket *string `json:"target_sub_bucket"`
			TargetPrefix    *string `json:"target_prefix"`
			TargetSuffix    *string `json:"target_suffix"`
			TargetKey       *string `json:"target_key"`
		} `json:"results"`
	}
	r := f.must(http.StatusOK, call{method: "POST", path: path + "/test", body: map[string]any{"name": "0231231.jpg"}})
	r.decode(t, &tried)
	key := regexp.MustCompile(`^inventory/north/aisle-2/023123/photos/raw/00000000-0000-8000-8000-000000000000\.jpg$`)
	if len(tried.Results) != 2 || tried.Results[0].TargetPrefix == nil || *tried.Results[0].TargetPrefix != "north/aisle-2" ||
		tried.Results[0].TargetSuffix == nil || *tried.Results[0].TargetSuffix != "photos/raw" ||
		tried.Results[0].TargetKey == nil || !key.MatchString(*tried.Results[0].TargetKey) ||
		tried.Results[1].TargetPrefix != nil || tried.Results[1].TargetSuffix != nil ||
		tried.Results[1].TargetKey == nil || !strings.HasPrefix(*tried.Results[1].TargetKey, "inventory/023123/") {
		t.Errorf("the test of a name = %s", r.body)
	}

	// Without them, the rules go back to version 2.
	f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{around("", "")}}})
	if document, err = f.meta.GetBucketConfig(t.Context(), "photos", bucket.ConfigTransformations); err != nil {
		t.Fatal(err)
	}
	if v, err := bucket.TransformationsDocumentVersion(document); err != nil || v != bucket.TransformationsVersion2 {
		t.Errorf("the stored document is of version %d, %v; want %d", v, err, bucket.TransformationsVersion2)
	}

	// Below metadata level 14, 503 and nothing changed.
	f.must(http.StatusNoContent, call{method: "DELETE", path: path})
	f.meta.Level = ports.Level13
	r = f.must(http.StatusServiceUnavailable, call{method: "PUT", path: path, body: map[string]any{"rules": []any{around("north", "")}}})
	// The detail names the levels, which the console reads to say that
	// the rule waits for the upgrade.
	if p := r.problem(t); p["code"] != "ServiceUnavailable" ||
		p["detail"] != "the cluster is at metadata level 13, sub-buckets around a transformation's item from 14" {
		t.Errorf("below level 14: problem = %s", r.body)
	}
	none("a rule with a prefix below level 14")
	f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{around("", "")}}})
}
