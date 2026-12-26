package adminapi

// Conceal is conceal, for the tests of package adminapi_test.
func Conceal(pattern string, body []byte) ([]byte, []string) {
	return conceal(pattern, body)
}

// PublicDetail is publicDetail, for the tests of package adminapi_test.
func PublicDetail(err error) string { return publicDetail(err) }

// RequiredFields returns the fields the body of each operation must give.
func RequiredFields() map[string][]string {
	return requiredFields()
}

// RequiredItemFields returns, for each operation, the fields each item of an
// array of its body must give.
func RequiredItemFields() map[string]map[string][]string {
	return requiredItemFields()
}

// RequiredObjectFields returns, for each operation, the fields each object
// of its body must give, by the object's dotted path.
func RequiredObjectFields() map[string]map[string][]string {
	return requiredObjectFields()
}

// AskedFirst returns the operations whose first question to the authorizer
// the request alone decides.
func AskedFirst() map[string]bool {
	out := map[string]bool{}
	for pattern := range askedFirstOf() {
		out[pattern] = true
	}
	return out
}

// ConcealedOperations returns the operations whose body is concealed whole.
func ConcealedOperations() map[string]bool {
	return concealedOperations()
}

// PolicyFields returns, for each operation whose body carries a policy
// document, the field that holds it.
func PolicyFields() map[string]string {
	return policyFields()
}
