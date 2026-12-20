package adminapi_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// The name transformations of every version through the management API
// (PLAN AS.8, ADR-0049): /transformation-rules carries rules of a pattern
// and of a name builder, a scope and a target with a template; the form of
// /transformations answers 409 for rules it cannot show.

// numberedRuleV2 copies the objects of every folder of "photos/" into
// target as "<item>/<item>_<n:4>.<ext>".
func numberedRuleV2(target string) map[string]any {
	return map[string]any{
		"label": "Numbered", "enabled": true,
		"scope": map[string]any{"prefix": "photos/", "exclude_nested": true},
		"name": map[string]any{
			"parts":     []any{map[string]any{"rest": true, "class": "any", "role": "ignore"}},
			"extension": "optional", "item_from": "folder",
		},
		"target": map[string]any{"bucket": target, "template": "{item}/{item}_{n:4}.{ext}"},
	}
}

// legacyRuleV2 is Albie's example in the form of every version.
func legacyRuleV2(target string) map[string]any {
	return map[string]any{
		"label": "Items by number", "enabled": true, "scope": map[string]any{},
		"pattern": map[string]any{"item_length": 6, "item_class": "digits", "sequence_length": 1, "extension": "required"},
		"target":  map[string]any{"bucket": target},
	}
}

// TestTransformationRulesRoundTrip: rules of a name builder and of a
// pattern are set, read back as they were given with their IDs and the
// document's version, kept by their IDs, refused when they cannot be kept,
// and removed.
func TestTransformationRulesRoundTrip(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	path := "/buckets/photos/transformation-rules"
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[],"version":1}` {
		t.Errorf("none yet = %s", got)
	}
	put := f.must(http.StatusOK, call{
		method: "PUT", path: path, headers: map[string]string{"Idempotency-Key": "rules-1"},
		body: map[string]any{"rules": []any{numberedRuleV2("items"), legacyRuleV2("items")}},
	})
	var kept struct {
		Version int              `json:"version"`
		Rules   []map[string]any `json:"rules"`
		Owner   map[string]any   `json:"owner"`
	}
	put.decode(t, &kept)
	if kept.Version != 4 || len(kept.Rules) != 2 || kept.Owner == nil {
		t.Fatalf("PUT = %s", put.body)
	}
	firstID := kept.Rules[0]["id"]
	for i, want := range []map[string]any{numberedRuleV2("items"), legacyRuleV2("items")} {
		got := kept.Rules[i]
		id, _ := got["id"].(string)
		if !ruleID.MatchString(id) {
			t.Errorf("rule %d has the ID %q", i, id)
		}
		if numbered, _ := got["numbered"].(bool); numbered != (i == 0) {
			t.Errorf("rule %d numbered %v", i, got["numbered"])
		}
		delete(got, "id")
		delete(got, "numbered")
		var asSent map[string]any
		data, _ := json.Marshal(want)
		_ = json.Unmarshal(data, &asSent)
		if i == 1 {
			delete(asSent, "scope") // an empty scope is answered as none
			got["scope"], asSent["scope"] = nil, nil
		}
		if !reflect.DeepEqual(got, asSent) {
			t.Errorf("rule %d read back as\n%v\nwant\n%v", i, got, asSent)
		}
	}
	if read := f.must(http.StatusOK, call{method: "GET", path: path}); strings.TrimSpace(string(read.body)) != strings.TrimSpace(string(put.body)) {
		t.Errorf("GET after PUT = %s, want %s", read.body, put.body)
	}
	// Kept by their IDs.
	edited := numberedRuleV2("items")
	edited["id"] = firstID
	edited["label"] = "Renamed"
	var again struct {
		Rules []map[string]any `json:"rules"`
	}
	f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{edited}}}).decode(t, &again)
	if len(again.Rules) != 1 || again.Rules[0]["id"] != firstID || again.Rules[0]["label"] != "Renamed" {
		t.Errorf("the rule as edited = %v", again.Rules)
	}
	// Rules that cannot be kept: 400 InvalidArgument.
	both := numberedRuleV2("items")
	both["pattern"] = legacyRuleV2("items")["pattern"]
	noScope := numberedRuleV2("items")
	delete(noScope, "scope")
	withPrefix := numberedRuleV2("items")
	withPrefix["target"] = map[string]any{"bucket": "items", "template": "{item}/{item}_{n}.{ext}", "prefix": "north"}
	emptySub := numberedRuleV2("items")
	emptySub["target"] = map[string]any{"bucket": "items", "sub_bucket": "", "template": "{item}/{item}_{n}.{ext}"}
	reserved := numberedRuleV2("items")
	reserved["target"] = map[string]any{"bucket": "items", "template": "con/{item}_{n}.{ext}"}
	for name, rule := range map[string]map[string]any{
		"a pattern and a name": both, "no scope": noScope, "a template with a target prefix": withPrefix,
		"an empty target sub-bucket": emptySub, "a directory Windows reserves": reserved,
	} {
		r := f.do(call{method: "PUT", path: path, bearer: f.root, body: map[string]any{"rules": []any{rule}}})
		if r.status != http.StatusBadRequest || r.problem(t)["code"] != "InvalidArgument" {
			t.Errorf("%s: PUT = %d %s, want 400 InvalidArgument", name, r.status, r.body)
		}
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: path, headers: map[string]string{"Idempotency-Key": "rules-2"}})
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: path}).body)); got != `{"rules":[],"version":1}` {
		t.Errorf("after DELETE = %s", got)
	}
}

// TestTheOldEndpointRefusesVersion4: /transformations cannot show rules of
// version 4, so it answers 409 to read them and to replace them - which
// would drop them unseen - and nothing is changed; rules of a pattern are
// read and set through it as before, and read through the new resource too.
// Its status and Run now still answer for rules of version 4.
func TestTheOldEndpointRefusesVersion4(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	old, path := "/buckets/photos/transformations", "/buckets/photos/transformation-rules"
	f.must(http.StatusOK, call{method: "PUT", path: old, body: map[string]any{"rules": []any{albiesRule("items")}}})
	var read struct {
		Version int `json:"version"`
		Rules   []struct {
			Pattern map[string]any `json:"pattern"`
			Target  map[string]any `json:"target"`
		} `json:"rules"`
	}
	f.must(http.StatusOK, call{method: "GET", path: path}).decode(t, &read)
	if read.Version != 1 || len(read.Rules) != 1 || read.Rules[0].Pattern["item_length"] != float64(6) || read.Rules[0].Target["bucket"] != "items" {
		t.Errorf("rules of a pattern through the new resource = %+v", read)
	}
	set := f.must(http.StatusOK, call{method: "PUT", path: path, body: map[string]any{"rules": []any{numberedRuleV2("items")}}})
	if p := f.must(http.StatusConflict, call{method: "GET", path: old}).problem(t); p["code"] != "Conflict" {
		t.Errorf("GET of version 4 through the old form = %v", p)
	}
	if p := f.must(http.StatusConflict, call{method: "PUT", path: old, body: map[string]any{"rules": []any{albiesRule("items")}}}).problem(t); p["code"] != "Conflict" {
		t.Errorf("PUT over version 4 through the old form = %v", p)
	}
	if after := f.must(http.StatusOK, call{method: "GET", path: path}); strings.TrimSpace(string(after.body)) != strings.TrimSpace(string(set.body)) {
		t.Errorf("a refused PUT changed the rules: %s", after.body)
	}
	// The status and Run now have no form of their own: those of the old
	// form answer for rules of version 4 too, as the console asks them.
	f.must(http.StatusOK, call{method: "GET", path: old + "/status"})
	f.must(http.StatusAccepted, call{method: "POST", path: old + "/runs", body: map[string]any{}})
	// Removed through the old form, they can be set through it again.
	f.must(http.StatusNoContent, call{method: "DELETE", path: old})
	f.must(http.StatusOK, call{method: "PUT", path: old, body: map[string]any{"rules": []any{albiesRule("items")}}})
}

// TestTryADraftOverHTTP: a draft rule is tried without being kept - the
// console's preview - and the rules of the bucket are tried without one; a
// draft that could not be kept is 400.
func TestTryADraftOverHTTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"photos", "items"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	path := "/buckets/photos/transformation-rules/test"
	draft := numberedRuleV2("items")
	draft["enabled"] = false
	for _, tt := range []struct {
		name string
		want string
	}{
		{"photos/box-7/IMG 1.JPG", `{"results":[{"extension":"JPG","item":"box-7","label":"Numbered","matched":true,"number":0,"numbered":true,"sequence":"",` +
			`"target_bucket":"items","target_key":"box-7/box-7_0000.JPG","target_template":"{item}/{item}_{n:4}.{ext}"}]}`},
		{"photos/aux/a.jpg", `{"results":[{"extension":"jpg","item":"aux","label":"Numbered","matched":true,"number":0,"numbered":true,"sequence":"",` +
			`"target_bucket":"items","target_key":"aux/aux_0000.jpg","target_template":"{item}/{item}_{n:4}.{ext}","warnings":["windows_reserved"]}]}`},
		{"photos/box-7/2026/a.jpg", `{"results":[{"label":"Numbered","matched":false,"numbered":true,"reason":"scope","target_bucket":"items",` +
			`"target_template":"{item}/{item}_{n:4}.{ext}"}]}`},
	} {
		c := call{method: "POST", path: path, body: map[string]any{"name": tt.name, "rule": draft}, headers: map[string]string{"Idempotency-Key": "try-1"}}
		for range 2 {
			r := f.must(http.StatusOK, c)
			if got := strings.TrimSpace(string(r.body)); got != tt.want || r.header.Get("Idempotent-Replayed") != "" {
				t.Errorf("trying %s = %s (replayed %q)\nwant %s", tt.name, got, r.header.Get("Idempotent-Replayed"), tt.want)
			}
		}
	}
	if got := strings.TrimSpace(string(f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/transformation-rules"}).body)); got != `{"rules":[],"version":1}` {
		t.Errorf("a draft was kept: %s", got)
	}
	// Without a draft, the bucket's enabled rules are tried.
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/transformation-rules", body: map[string]any{"rules": []any{legacyRuleV2("items")}}})
	var results struct {
		Results []map[string]any `json:"results"`
	}
	f.must(http.StatusOK, call{method: "POST", path: path, body: map[string]any{"name": "0231231.jpg"}}).decode(t, &results)
	if len(results.Results) != 1 {
		t.Fatalf("the bucket's rules tried = %+v", results)
	}
	if id, ok := results.Results[0]["rule_id"].(string); !ok || !ruleID.MatchString(id) ||
		results.Results[0]["target_key"] != "023123/00000000-0000-8000-8000-000000000000.jpg" {
		t.Errorf("the bucket's rules tried = %+v", results)
	}
	bad := numberedRuleV2("items")
	bad["target"] = map[string]any{"bucket": "items", "template": "{n}.{ext}"}
	for name, body := range map[string]any{
		"a draft that could not be kept": map[string]any{"name": "photos/a/b.jpg", "rule": bad},
		"no name":                        map[string]any{"name": "", "rule": draft},
	} {
		if r := f.do(call{method: "POST", path: path, bearer: f.root, body: body}); r.status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
}
