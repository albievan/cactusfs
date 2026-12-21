package iam

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// maxNameLength bounds the name of a user, group, role or policy.
const maxNameLength = 64

// maxAttachments bounds the groups, roles and policies of one entity.
const maxAttachments = 64

// ValidateName reports whether name may name a user, group, role or policy:
// 1 to 64 letters, digits and "+=,.@_-", as in IAM. Names are case
// sensitive. The error wraps domain.ErrInvalidArgument.
func ValidateName(name string) error {
	if name == "" || len(name) > maxNameLength {
		return fmt.Errorf("%w: name must be 1 to %d characters", domain.ErrInvalidArgument, maxNameLength)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !letter && c != '+' && c != '=' && c != ',' && c != '.' && c != '@' && c != '_' && c != '-' {
			return fmt.Errorf("%w: name %q: letters, digits and +=,.@_- only", domain.ErrInvalidArgument, name)
		}
	}
	return nil
}

func validateNames(kind string, names []string) error {
	if len(names) > maxAttachments {
		return fmt.Errorf("%w: more than %d %s", domain.ErrInvalidArgument, maxAttachments, kind)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if err := ValidateName(name); err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("%w: %s %q is listed twice", domain.ErrInvalidArgument, kind, name)
		}
		seen[name] = true
	}
	return nil
}

// The bounds of a user's own sharing limits (ADR-0053), the same as those
// of the global settings of sharing by email (share.MaxMaxObjectBytes and
// share.MaxMaxSharesPerDay are these): package share imports this one, so
// they are kept here.
const (
	// MaxShareObjectBytes is the most a user's largest file sent by email
	// may be: 64 GiB.
	MaxShareObjectBytes = 64 << 30
	// MaxSharesPerDay is the most files a user may be let send by email in
	// 24 hours.
	MaxSharesPerDay = 1000
)

// ValidateShareLimits reports whether a user's own sharing limits can be
// kept (ADR-0053): each 0 (none - the global setting holds), or bytes 1 to
// MaxShareObjectBytes and perDay 1 to MaxSharesPerDay. The error wraps
// domain.ErrInvalidArgument.
func ValidateShareLimits(bytes int64, perDay int) error {
	if bytes < 0 || bytes > MaxShareObjectBytes {
		return fmt.Errorf("%w: the largest file a user sends by email is 1 byte to %d GiB", domain.ErrInvalidArgument, MaxShareObjectBytes>>30)
	}
	if perDay < 0 || perDay > MaxSharesPerDay {
		return fmt.Errorf("%w: a user may send 1 to %d files a day by email", domain.ErrInvalidArgument, MaxSharesPerDay)
	}
	return nil
}

// User is somebody, or something, that acts: the owner of API keys and, with
// a password, a console account. What a user may do comes from the roles the
// user holds directly and through groups.
type User struct {
	Name string
	// Groups are the groups the user belongs to; Roles the roles held
	// directly.
	Groups []string
	Roles  []string
	// Policies are the policies the user holds directly, beside those of
	// their roles and groups (PLAN Goal AA, ADR-0037).
	Policies []string
	// Disabled suspends the user: every key and session stops working, and
	// nothing is deleted.
	Disabled bool
	// PasswordHash is the encoded hash of the console password, or empty
	// for a user who cannot sign in to the console.
	PasswordHash string
	// Email is where a link to reset the password is sent (PLAN Goal W,
	// ADR-0036); empty for none. It is personal data: never logged, never
	// in an audit record.
	Email string
	// MaxUploadBytes is the size of the largest object the user may
	// upload, in bytes, 1 to object.MaxMultipartSize, above or below the
	// deployment's default; 0 means the default (ADR-0046).
	MaxUploadBytes int64
	// MaxShareBytes is the size of the largest file the user may send by
	// email, in bytes, 1 to MaxShareObjectBytes, above or below the global
	// setting; 0 means the global setting (ADR-0053).
	MaxShareBytes int64
	// MaxSharesPerDay is how many files the user may send by email in 24
	// hours, 1 to MaxSharesPerDay, above or below the global setting; 0
	// means the global setting (ADR-0053).
	MaxSharesPerDay int
	CreatedAt       time.Time
	// LastSignInAt is when the user last signed in to the console: a new
	// session opened with their password (ADR-0047). Zero when none is
	// recorded - sign-ins are recorded from entry schema 14. It is not
	// what an administrator edits: it is not part of Version, and a change
	// of the user neither keeps nor sends it.
	LastSignInAt time.Time
}

// Validate reports whether the user is well formed.
func (u User) Validate() error {
	if err := ValidateName(u.Name); err != nil {
		return err
	}
	if err := validateNames("groups", u.Groups); err != nil {
		return err
	}
	if u.Email != "" {
		if err := ValidateEmail(u.Email); err != nil {
			return err
		}
	}
	if err := validateNames("policies", u.Policies); err != nil {
		return err
	}
	if u.MaxUploadBytes != 0 {
		if err := object.ValidateUploadLimit("the maximum upload size of a user", u.MaxUploadBytes); err != nil {
			return err
		}
	}
	if err := ValidateShareLimits(u.MaxShareBytes, u.MaxSharesPerDay); err != nil {
		return err
	}
	return validateNames("roles", u.Roles)
}

// Version is a version of what is stored of the user, for a precondition
// (If-Match, PLAN Goal AA): it changes with any of the user's groups,
// roles, policies, status, email address or time of creation. The password
// hash is not part of it: a change of password alone is no change another
// administrator's edit could undo, since an edit that names no password
// keeps the one there is. The upload limit is part of it only when it is
// set (ADR-0046): the version of a user without one is what the releases
// before compute, as members of both compute it where an entry is applied.
// The last sign-in is never part of it (ADR-0047): signing in is no change an
// administrator's edit could undo, and must not make that edit fail. The
// sharing limits are part of it only when either is set (ADR-0053), as one
// list of three - "share", the bytes and the count - which no list of the
// upload limit (one string) reads as.
func (u User) Version() string {
	lists := [][]string{
		{u.Name},
		u.Groups, u.Roles, u.Policies,
		{strconv.FormatBool(u.Disabled), u.Email, u.CreatedAt.UTC().Format(time.RFC3339Nano)},
	}
	if u.MaxUploadBytes != 0 {
		lists = append(lists, []string{strconv.FormatInt(u.MaxUploadBytes, 10)})
	}
	if u.MaxShareBytes != 0 || u.MaxSharesPerDay != 0 {
		lists = append(lists, []string{"share", strconv.FormatInt(u.MaxShareBytes, 10), strconv.Itoa(u.MaxSharesPerDay)})
	}
	return version("user", lists...)
}

// Version is a version of what is stored of the group, for a precondition.
func (g Group) Version() string {
	return version("group", []string{g.Name}, g.Roles, []string{g.CreatedAt.UTC().Format(time.RFC3339Nano)})
}

// version hashes lists of strings, each list and each string as a
// netstring, so that no two different contents read the same.
func version(kind string, lists ...[]string) string {
	h := sha256.New()
	field := func(s string) {
		// A netstring: "<length>:<bytes>,".
		h.Write([]byte(strconv.Itoa(len(s)) + ":" + s + ","))
	}
	field(kind)
	for _, list := range lists {
		field(strconv.Itoa(len(list)))
		for _, s := range list {
			field(s)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Group is a set of users that hold roles together.
type Group struct {
	Name      string
	Roles     []string
	CreatedAt time.Time
}

// Validate reports whether the group is well formed.
func (g Group) Validate() error {
	if err := ValidateName(g.Name); err != nil {
		return err
	}
	return validateNames("roles", g.Roles)
}

// Role is a named set of policies.
type Role struct {
	Name     string
	Policies []string
	// BuiltIn marks a role that ships with the product; it cannot be
	// changed or removed.
	BuiltIn   bool
	CreatedAt time.Time
}

// Validate reports whether the role is well formed.
func (r Role) Validate() error {
	if err := ValidateName(r.Name); err != nil {
		return err
	}
	return validateNames("policies", r.Policies)
}

// Policy is a named policy document.
type Policy struct {
	Name     string
	Document Document
	// BuiltIn marks a policy that ships with the product.
	BuiltIn   bool
	CreatedAt time.Time
}

// Validate reports whether the policy is well formed.
func (p Policy) Validate() error {
	if err := ValidateName(p.Name); err != nil {
		return err
	}
	return p.Document.Validate()
}

// APIKey is a credential of a user: an access key ID and a secret. The
// secret is stored sealed through the KMS and shown once, when the key is
// made.
type APIKey struct {
	AccessKeyID string
	// Owner is the user the key acts as. A key can never do more than its
	// owner.
	Owner string
	// Secret is the sealed secret half.
	Secret SealedSecret
	// Description says what the key is for.
	Description string
	// InlinePolicy, when set, narrows what the key may do: a request must
	// be allowed by the owner's policies and by this one.
	InlinePolicy *Document
	// ExpiresAt, when not zero, is when the key stops working.
	ExpiresAt time.Time
	CreatedAt time.Time
	// LastUsedAt is when the key last authenticated a request, to within a
	// few minutes; zero when it never did.
	LastUsedAt time.Time
}

// maxDescriptionLength bounds the description of a key.
const maxDescriptionLength = 256

// Validate reports whether the key is well formed.
func (k APIKey) Validate() error {
	if err := ValidateAccessKeyID(k.AccessKeyID); err != nil {
		return err
	}
	if err := ValidateName(k.Owner); err != nil {
		return err
	}
	if len(k.Description) > maxDescriptionLength {
		return fmt.Errorf("%w: description longer than %d bytes", domain.ErrInvalidArgument, maxDescriptionLength)
	}
	if k.InlinePolicy != nil {
		return k.InlinePolicy.Validate()
	}
	return nil
}

// Expired reports whether the key has stopped working at the given time.
func (k APIKey) Expired(now time.Time) bool {
	return !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt)
}

// Identity is everything that decides what a request made with an API key
// may do, resolved at one moment: the key, its owner, and every policy that
// reaches the owner through roles and groups.
type Identity struct {
	Key  APIKey
	User User
	// Policies are the documents of every policy of every role the user
	// holds directly or through a group.
	Policies []Document
	// PolicyNames are the names of the policies of Policies, in the same
	// order: PolicyNames[i] is the name of Policies[i]. They are held in
	// memory only, and decide nothing.
	PolicyNames []string
}

// RoleNames returns the roles a user holds, directly and through the given
// groups, without duplicates, sorted.
func RoleNames(user User, groups []Group) []string {
	names := slices.Clone(user.Roles)
	for _, group := range groups {
		names = append(names, group.Roles...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}
