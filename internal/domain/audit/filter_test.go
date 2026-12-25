package audit_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
)

func TestFilterValidate(t *testing.T) {
	t.Parallel()
	eight := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for name, tt := range map[string]struct {
		f  audit.Filter
		ok bool
	}{
		"none":                       {audit.Filter{}, true},
		"an action":                  {audit.Filter{Actions: []string{"notification:Delivered"}}, true},
		"a beginning":                {audit.Filter{Actions: []string{"notification:*"}}, true},
		"every action":               {audit.Filter{Actions: []string{"*"}}, true},
		"eight":                      {audit.Filter{Actions: eight}, true},
		"nine":                       {audit.Filter{Actions: append(eight, "i")}, false},
		"an empty action":            {audit.Filter{Actions: []string{""}}, false},
		"a star inside":              {audit.Filter{Actions: []string{"notification:*ed"}}, false},
		"two stars":                  {audit.Filter{Actions: []string{"a**"}}, false},
		"a space":                    {audit.Filter{Actions: []string{"admin: Put"}}, false},
		"a long action":              {audit.Filter{Actions: []string{strings.Repeat("a", audit.MaxFilterAction+1)}}, false},
		"an action of the longest":   {audit.Filter{Actions: []string{strings.Repeat("a", audit.MaxFilterAction)}}, true},
		"not ASCII":                  {audit.Filter{Actions: []string{"admin:Pütt"}}, false},
		"a resource":                 {audit.Filter{Resource: "arn:cactusfs:admin:::target/hook"}, true},
		"a resource with a space":    {audit.Filter{Resource: "arn:cactusfs:s3:::photos/a b.jpg"}, true},
		"a resource with a new line": {audit.Filter{Resource: "arn:\n"}, false},
		"a resource not UTF-8":       {audit.Filter{Resource: "arn:\xff"}, false},
		"a long resource":            {audit.Filter{Resource: strings.Repeat("r", audit.MaxFieldLength+1)}, false},
	} {
		err := tt.f.Validate()
		if (err == nil) != tt.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFilterMatches(t *testing.T) {
	t.Parallel()
	delivered := audit.Record{Action: "notification:Delivered", Resource: "arn:cactusfs:admin:::target/hook"}
	put := audit.Record{Action: "admin:PutTarget", Resource: "arn:cactusfs:admin:::target/hook"}
	other := audit.Record{Action: "notification:Failed", Resource: "arn:cactusfs:admin:::target/bus"}
	for name, tt := range map[string]struct {
		f    audit.Filter
		want [3]bool
	}{
		"none":                    {audit.Filter{}, [3]bool{true, true, true}},
		"an action":               {audit.Filter{Actions: []string{"notification:Delivered"}}, [3]bool{true, false, false}},
		"a beginning":             {audit.Filter{Actions: []string{"notification:*"}}, [3]bool{true, false, true}},
		"two":                     {audit.Filter{Actions: []string{"admin:Put*", "notification:Failed"}}, [3]bool{false, true, true}},
		"an action is not a part": {audit.Filter{Actions: []string{"notification:Deliver"}}, [3]bool{false, false, false}},
		"a resource":              {audit.Filter{Resource: "arn:cactusfs:admin:::target/hook"}, [3]bool{true, true, false}},
		"a resource is whole":     {audit.Filter{Resource: "arn:cactusfs:admin:::target/ho"}, [3]bool{false, false, false}},
		"both":                    {audit.Filter{Actions: []string{"notification:*"}, Resource: "arn:cactusfs:admin:::target/hook"}, [3]bool{true, false, false}},
	} {
		for i, r := range []audit.Record{delivered, put, other} {
			if got := tt.f.Matches(r); got != tt.want[i] {
				t.Errorf("%s: Matches(%s %s) = %v", name, r.Action, r.Resource, got)
			}
		}
		if tt.f.Empty() != (name == "none") {
			t.Errorf("%s: Empty = %v", name, tt.f.Empty())
		}
	}
}

// FuzzFilter: a valid filter of one action matches exactly the records
// whose action is it, or begins with what precedes its '*'.
func FuzzFilter(f *testing.F) {
	f.Add("notification:*", "notification:Delivered")
	f.Add("admin:PutTarget", "admin:PutTarget")
	f.Add("*", "")
	f.Fuzz(func(t *testing.T, action, recorded string) {
		filter := audit.Filter{Actions: []string{action}}
		if filter.Validate() != nil {
			return
		}
		prefix, wild := strings.CutSuffix(action, "*")
		want := recorded == action || (wild && strings.HasPrefix(recorded, prefix))
		if got := filter.Matches(audit.Record{Action: recorded}); got != want {
			t.Fatalf("Matches(%q) by %q = %v", recorded, action, got)
		}
	})
}
