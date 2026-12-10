package app

import (
	"context"
	"fmt"
	"slices"

	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// BucketLinksService tells what is linked to a bucket (PLAN Goal T,
// ADR-0035): the identity policies whose statements name it or keys of it,
// the roles that hold them, and the groups and users that hold those roles.
// A link says that a statement is about the bucket, never what it allows -
// that is the authorizer's, and "Who may do this?" asks it.
type BucketLinksService struct {
	iam     ports.IAMStore
	buckets ports.BucketStore
	authz   ports.Authorizer
}

// NewBucketLinksService returns a BucketLinksService.
func NewBucketLinksService(store ports.IAMStore, buckets ports.BucketStore, authz ports.Authorizer) *BucketLinksService {
	return &BucketLinksService{iam: store, buckets: buckets, authz: authz}
}

// LinkedPolicy is a policy with the statements of it that name the bucket.
type LinkedPolicy struct {
	Name       string
	BuiltIn    bool
	Statements []iam.StatementLink
}

// LinkedRole is a role that holds linked policies.
type LinkedRole struct {
	Name     string
	Policies []string
}

// LinkedGroup is a group that holds linked roles.
type LinkedGroup struct {
	Name  string
	Roles []string
}

// LinkedUser is a user who holds linked roles, directly or through groups.
type LinkedUser struct {
	Name     string
	Disabled bool
	// Roles are the linked roles the user holds directly.
	Roles []string
	// Groups are the linked groups the user is in.
	Groups []string
	// Policies are the linked policies the user holds as their own (PLAN
	// Goal AA).
	Policies []string
}

// BucketLinks is what is linked to a bucket, as far as the caller may see.
type BucketLinks struct {
	Bucket   string
	Policies []LinkedPolicy
	// RolesIncluded, GroupsIncluded and UsersIncluded say that the caller
	// may list them: the part is then what is linked; without, it is empty
	// and says nothing.
	RolesIncluded  bool
	Roles          []LinkedRole
	GroupsIncluded bool
	Groups         []LinkedGroup
	UsersIncluded  bool
	Users          []LinkedUser
}

// Links returns what is linked to a bucket. Its gate is admin:ListPolicies,
// the action that shows every policy document already: refused, it is
// audited and nothing is read. The roles, groups and users are included
// where the caller is allowed admin:ListRoles, admin:ListGroups and
// admin:ListUsers - decided with Allowed, not audited. Whether the bucket is
// there is told only to who may know its name: who is allowed
// s3:ListAllMyBuckets, or s3:ListBucket on it (ADR-0034); anybody else is
// refused through the gate whether it is there or not, so that the answer
// is no way to find out which buckets there are. A bucket that is not there
// is then domain.ErrBucketNotFound.
func (s *BucketLinksService) Links(ctx context.Context, principal iam.Principal, bucketName string) (BucketLinks, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionListPolicies, Resource: iam.Resource{Admin: "policy"}}); err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	listAll, err := s.authz.Allowed(ctx, iam.Request{Principal: principal, Action: iam.ActionListAllMyBuckets})
	if err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	if !listAll {
		if err := s.authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: bucketName}}); err != nil {
			return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
		}
	}
	if _, err := s.buckets.GetBucket(ctx, bucketName); err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	policies, err := s.iam.ListPolicies(ctx)
	if err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	out := BucketLinks{Bucket: bucketName, Policies: []LinkedPolicy{}, Roles: []LinkedRole{}, Groups: []LinkedGroup{}, Users: []LinkedUser{}}
	linked := map[string]bool{}
	for _, policy := range policies {
		if statements := iam.BucketLinks(policy.Document, bucketName); len(statements) > 0 {
			out.Policies = append(out.Policies, LinkedPolicy{Name: policy.Name, BuiltIn: policy.BuiltIn, Statements: statements})
			linked[policy.Name] = true
		}
	}
	may := func(action iam.Action, kind string) (bool, error) {
		return s.authz.Allowed(ctx, iam.Request{Principal: principal, Action: action, Resource: iam.Resource{Admin: kind}})
	}
	if out.RolesIncluded, err = may(iam.ActionListRoles, "role"); err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	if out.GroupsIncluded, err = may(iam.ActionListGroups, "group"); err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	if out.UsersIncluded, err = may(iam.ActionListUsers, "user"); err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	if !out.RolesIncluded && !out.GroupsIncluded && !out.UsersIncluded {
		return out, nil
	}
	// Which roles hold linked policies is needed for the groups and users too.
	roles, err := s.iam.ListRoles(ctx)
	if err != nil {
		return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
	}
	linkedRoles := map[string]bool{}
	for _, role := range roles {
		var held []string
		for _, policy := range role.Policies {
			if linked[policy] {
				held = append(held, policy)
			}
		}
		if len(held) > 0 {
			linkedRoles[role.Name] = true
			if out.RolesIncluded {
				out.Roles = append(out.Roles, LinkedRole{Name: role.Name, Policies: held})
			}
		}
	}
	linkedGroups := map[string]bool{}
	if out.GroupsIncluded || out.UsersIncluded {
		groups, err := s.iam.ListGroups(ctx)
		if err != nil {
			return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
		}
		for _, group := range groups {
			held := slices.DeleteFunc(slices.Clone(group.Roles), func(role string) bool { return !linkedRoles[role] })
			if len(held) > 0 {
				linkedGroups[group.Name] = true
				if out.GroupsIncluded {
					out.Groups = append(out.Groups, LinkedGroup{Name: group.Name, Roles: held})
				}
			}
		}
	}
	if out.UsersIncluded {
		users, err := s.iam.ListUsers(ctx)
		if err != nil {
			return BucketLinks{}, fmt.Errorf("bucketlinks.Links: %w", err)
		}
		for _, user := range users {
			roles := slices.DeleteFunc(slices.Clone(user.Roles), func(role string) bool { return !linkedRoles[role] })
			groups := slices.DeleteFunc(slices.Clone(user.Groups), func(group string) bool { return !linkedGroups[group] })
			own := slices.DeleteFunc(slices.Clone(user.Policies), func(policy string) bool { return !linked[policy] })
			if len(roles) > 0 || len(groups) > 0 || len(own) > 0 {
				// A user's groups are named only where the caller may list groups.
				if !out.GroupsIncluded {
					groups = nil
				}
				out.Users = append(out.Users, LinkedUser{Name: user.Name, Disabled: user.Disabled, Roles: roles, Groups: groups, Policies: own})
			}
		}
	}
	if !out.RolesIncluded {
		out.Roles = []LinkedRole{}
	}
	return out, nil
}
