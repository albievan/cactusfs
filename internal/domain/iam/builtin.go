package iam

// Built-in roles. Each has one built-in policy of the same name. They exist
// in every deployment, cannot be changed or removed, and are not stored:
// they are part of the binary, so that they mean the same everywhere and an
// upgrade can extend them.
const (
	RoleClusterAdmin = "cluster-admin"
	RoleBucketAdmin  = "bucket-admin"
	RoleReadWrite    = "read-write"
	RoleReadOnly     = "read-only"
	RoleAuditor      = "auditor"
)

func statement(actions, resources []string) Document {
	return Document{Version: PolicyVersion, Statements: []Statement{{Effect: Allow, Actions: actions, Resources: resources}}}
}

// BuiltInPolicies returns the built-in policies by name.
func BuiltInPolicies() map[string]Document {
	everything := []string{"*"}
	// Every built-in role may read the catalogue of tags (ADR-0018); only
	// the cluster-admin, by "admin:*", changes it.
	readCatalogue := []string{string(ActionListTagDefinitions), string(ActionGetTagDefinition)}
	return map[string]Document{
		// Everything a user can be allowed: all of S3 and all of
		// administration. (Node RPC is not something a policy can grant.)
		RoleClusterAdmin: statement([]string{"s3:*", "admin:*"}, everything),
		// All of S3 on every bucket - the tag rules of a bucket included
		// (ADR-0018) - and of administration only the preview of objects
		// it may read anyway (ADR-0028), reading the catalogue of tags, and
		// reading the catalogue of the policy language, which the builder
		// of a bucket's policy needs (ADR-0032).
		// It also sees every file sent by email (Albie, 2026-12-21, open
		// question 108), not only its own.
		RoleBucketAdmin: statement(append([]string{
			"s3:*", string(ActionPreviewObject), string(ActionGetPolicyCatalogue),
			string(ActionListEmailShares), string(ActionGetEmailShare),
		}, readCatalogue...), everything),
		// Read and write objects; buckets can be listed, not made or removed.
		RoleReadWrite: statement(append([]string{
			"s3:ListAllMyBuckets", "s3:ListBucket", "s3:GetBucketLocation",
			"s3:GetObject", "s3:PutObject", "s3:DeleteObject",
			// Versions can be read. Removing one for good is not part of
			// this role: deleting an object in a bucket that keeps
			// versions leaves every version where it was.
			"s3:GetObjectVersion", "s3:ListBucketVersions", "s3:GetBucketVersioning",
			// Who may begin a multipart upload may also see and end
			// what it began: an interrupted transfer is cleaned up by
			// the client that made it.
			"s3:AbortMultipartUpload", "s3:ListMultipartUploadParts", "s3:ListBucketMultipartUploads",
			// What it may download, it may see in the console.
			string(ActionPreviewObject),
		}, readCatalogue...), everything),
		RoleReadOnly: statement(append([]string{
			"s3:ListAllMyBuckets", "s3:ListBucket", "s3:GetBucketLocation", "s3:GetObject",
			"s3:GetObjectVersion", "s3:ListBucketVersions", "s3:GetBucketVersioning",
			string(ActionPreviewObject),
		}, readCatalogue...), everything),
		// Look at how the deployment is run, change nothing, read no object
		// - and preview none: admin:PreviewObject begins with neither Get
		// nor List. Of releases (ADR-0029) it reads what the node knows,
		// admin:GetUpdates, and neither asks the source nor upgrades. The
		// catalogue of tags, and that of the policy language, it reads by
		// the same two wildcards; it explains nobody's access
		// (admin:ExplainAccess begins with neither).
		RoleAuditor: statement([]string{"admin:Get*", "admin:List*"}, everything),
	}
}

// BuiltInRoles returns the built-in roles by name.
func BuiltInRoles() map[string]Role {
	roles := map[string]Role{}
	for name := range BuiltInPolicies() {
		roles[name] = Role{Name: name, Policies: []string{name}, BuiltIn: true}
	}
	return roles
}

// IsBuiltIn reports whether name is the name of a built-in role and policy.
func IsBuiltIn(name string) bool {
	_, ok := BuiltInPolicies()[name]
	return ok
}
