package audit

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
)

// The bounds of a filtered reading of the audit trail (PLAN BO.9).
const (
	// MaxFilterActions is how many actions a filter names at most.
	MaxFilterActions = 8
	// MaxFilterAction is how long an action of a filter is at most.
	MaxFilterAction = 128
	// MaxScan is how many records one filtered reading looks at: past it,
	// the reading says how far it came, and is read on from there.
	MaxScan = 10_000
)

// Filter chooses records of the audit trail: those of any of Actions - each
// an action whole, or a beginning that ends in '*' - and of Resource,
// whole. What is not given chooses every record.
type Filter struct {
	Actions  []string
	Resource string
}

// Empty reports whether the filter chooses every record.
func (f Filter) Empty() bool {
	return len(f.Actions) == 0 && f.Resource == ""
}

// Validate reports, with an error that wraps domain.ErrInvalidArgument, a
// filter that cannot be: more than MaxFilterActions actions; an action that
// is empty, longer than MaxFilterAction, not printable ASCII, or that holds
// a '*' anywhere but at its end; a resource longer than MaxFieldLength, not
// UTF-8, or with a control character.
func (f Filter) Validate() error {
	if len(f.Actions) > MaxFilterActions {
		return fmt.Errorf("%w: at most %d actions are filtered by", domain.ErrInvalidArgument, MaxFilterActions)
	}
	for i, action := range f.Actions {
		star := strings.IndexByte(action, '*')
		if action == "" || len(action) > MaxFilterAction || !printable(action) || (star >= 0 && star != len(action)-1) {
			return fmt.Errorf("%w: action %d of the filter is an action, or its beginning and '*', of 1 to %d printable characters", domain.ErrInvalidArgument, i, MaxFilterAction)
		}
	}
	if len(f.Resource) > MaxFieldLength || !utf8.ValidString(f.Resource) || strings.ContainsFunc(f.Resource, unicode.IsControl) {
		return fmt.Errorf("%w: the resource of the filter is at most %d bytes of text", domain.ErrInvalidArgument, MaxFieldLength)
	}
	return nil
}

// Matches reports whether the filter chooses r.
func (f Filter) Matches(r Record) bool {
	if f.Resource != "" && r.Resource != f.Resource {
		return false
	}
	if len(f.Actions) == 0 {
		return true
	}
	for _, action := range f.Actions {
		if prefix, wild := strings.CutSuffix(action, "*"); wild && strings.HasPrefix(r.Action, prefix) || action == r.Action {
			return true
		}
	}
	return false
}

// printable reports whether s is printable ASCII without spaces.
func printable(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}
