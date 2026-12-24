package throttle

// API names an inbound API whose operations are throttled.
type API string

// The throttled APIs.
const (
	// APIS3 is the S3 API; its operations are named by their S3 names
	// (GetObject, PutObject, ListObjectsV2 ...).
	APIS3 API = "s3"
	// APIAdmin is the management API; its operations are named by their
	// operationId in api/openapi/admin.yaml.
	APIAdmin API = "admin"
)

// Operations of the management API that are never throttled (ADR-0059,
// "Exemptions"). The throttle operations are named here before the
// contract defines them (PLAN BR.1 uses these operationIds).
const (
	// OpSignIn signs a console user in.
	OpSignIn = "signIn"
	// OpGetSession reads the caller's session.
	OpGetSession = "getSession"
	// OpSignOut ends the caller's session.
	OpSignOut = "signOut"
	// OpUnlockSession unlocks a locked session.
	OpUnlockSession = "unlockSession"
	// OpGetOpenAPIJSON serves the contract as JSON.
	OpGetOpenAPIJSON = "getOpenAPIJSON"
	// OpGetOpenAPIYAML serves the contract as YAML.
	OpGetOpenAPIYAML = "getOpenAPIYAML"
	// OpGetThrottleSettings reads the throttle settings.
	OpGetThrottleSettings = "getThrottleSettings"
	// OpPutThrottleSettings replaces the throttle settings: exempt so that
	// an administrator can always undo a bad setting.
	OpPutThrottleSettings = "putThrottleSettings"
	// OpExplainThrottle explains which limits apply to a request.
	OpExplainThrottle = "explainThrottle"
	// OpGetThrottleStatus reads the throttle status of every node.
	OpGetThrottleStatus = "getThrottleStatus"
)

// ExemptOperations returns the operations of api that are never
// throttled, as a new slice. No operation of the S3 API is exempt. What
// is not an operation of either API - health, readiness, metrics, the
// console's assets, Swagger UI, node RPC and Raft, and the node's own
// services and activities - never reaches admission at all.
func ExemptOperations(api API) []string {
	if api != APIAdmin {
		return nil
	}
	return []string{
		OpSignIn, OpGetSession, OpSignOut, OpUnlockSession,
		OpGetOpenAPIJSON, OpGetOpenAPIYAML,
		OpGetThrottleSettings, OpPutThrottleSettings, OpExplainThrottle, OpGetThrottleStatus,
	}
}

// Exempt reports whether operation of api is never throttled: whether it
// is one of ExemptOperations(api). It allocates nothing.
func Exempt(api API, operation string) bool {
	if api != APIAdmin {
		return false
	}
	switch operation {
	case OpSignIn, OpGetSession, OpSignOut, OpUnlockSession,
		OpGetOpenAPIJSON, OpGetOpenAPIYAML,
		OpGetThrottleSettings, OpPutThrottleSettings, OpExplainThrottle, OpGetThrottleStatus:
		return true
	}
	return false
}
